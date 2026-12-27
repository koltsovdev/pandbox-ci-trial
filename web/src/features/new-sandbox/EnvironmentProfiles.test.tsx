import {catalogFixture} from "./catalogFixture.test-utils";
import profilesFixture from "../../../../testdata/preparation-projector.json";
// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from "@testing-library/react";
import { MantineProvider } from "@mantine/core";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import {
  api,
  APIError,
  type EnvironmentDefinition,
  type EnvironmentProfile,
} from "../../api";
import { EnvironmentProfiles } from "./EnvironmentProfiles";
import { EnvironmentSummary } from "./ProfileEditor";
const resolution = {
  workspace_image: "image",
  environment_fingerprint: "ready",
  valid_until: "2099-01-01T00:00:00Z",
  tools: [
    { id: "codex", version: "0.157.0" },
    { id: "gitlab-cli", version: "1.116.0" },
  ],
  services: [],
};
const profile: EnvironmentProfile = {
  id: "default",
  name: "Default",
  revision: 1,
  status: "ready",
  ready: resolution,
  desired: resolution,
  definition: {
    tools: [
      { id: "codex", selector: { kind: "latest" } },
      { id: "gitlab-cli", selector: { kind: "latest" } },
    ],
    services: [],
  },
};
vi.mock("../auth/AuthGate", () => ({ useAuthControls: () => ({ requestFresh: vi.fn() }) }));
beforeEach(() => {
 vi.spyOn(api,"apiConnections").mockResolvedValue({api_connections:[]});
  vi.stubGlobal(
    "matchMedia",
    vi.fn().mockReturnValue({
      matches: false,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    }),
  );
  vi.spyOn(api, "environmentProfiles").mockResolvedValue({
    profiles: [profile],
    server_time: new Date().toISOString(),
  });
  vi.spyOn(api, "components").mockResolvedValue({
    components: [
      {
        kind: "tools",
        short: "go",
        name: "Go",
        description: "Go programming language",
        purpose: "Available in the terminal",
        symbol: "GO",
      },
    ],
    next_page: null,
  });
  vi.spyOn(api, "componentVersions").mockResolvedValue({catalog_revision:1,saved_release_count:3,complete:true,fresh:true,retry_after_ms:2000,server_time:new Date().toISOString(),published_at:new Date().toISOString(),latest:null,refresh:{phase:"idle" as const,generation:1,attempts:1},
    latest_version: "1.26.2",
    versions: [{ version: "1.6" }, { version: "1.6.4" }, { version: "1.6.3" }],
    next_page: null,
  });
});
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});
async function openGo() {
  render(
    <MantineProvider>
      <EnvironmentProfiles opened selectedID="default" onSelect={() => {}} />
    </MantineProvider>,
  );
  fireEvent.click(
    await screen.findByRole("button", { name: "+ Create profile" }),
  );
  fireEvent.change(screen.getByRole("textbox", { name: "Profile name" }), {
    target: { value: "Go workspace" },
  });
  fireEvent.click(screen.getByRole("button", { name: "+ Add component" }));
  fireEvent.click(
    await screen.findByRole("option", { name: "Go — Go programming language" }),
  );
  fireEvent.click(
    screen.getByRole("button", { name: /^Version for Go: Latest(?: \([^)]+\))?$/ }),
  );
}
it("keeps version search separate from the chosen selector and saves explicit fixed versions", async () => {
  let saved: EnvironmentDefinition | undefined;
  vi.spyOn(api, "createEnvironmentProfile").mockImplementation(
    async (name, definition) => {
      saved = definition;
      return {
        profile: {
          ...profile,
          id: "new",
          name,
          definition,
          status: "preparing",
        },
      };
    },
  );
  await openGo();
  fireEvent.change(
    screen.getByRole("combobox", { name: "Search versions for Go" }),
    { target: { value: "go1.6" } },
  );
  expect(
    screen.getByRole("button", { name: /^Version for Go: Latest(?: \([^)]+\))?$/ }),
  ).toBeInTheDocument();
  fireEvent.click(await screen.findByRole("option", { name: "1.6.4" }));
  expect(
    screen.getByRole("button", { name: "Version for Go: 1.6.4" }),
  ).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Save and prepare" }));
  await waitFor(() =>
    expect(saved?.tools.find((item) => item.id === "go")?.selector).toEqual({
      kind: "exact",
      version: "1.6.4",
    }),
  );
  expect(saved?.componentOrder).toEqual([
    "tools:codex",
    "tools:gitlab-cli",
    "tools:go",
  ]);
}, 10000);
it("requests missing versions through the worker before explicit selection", async () => {
  vi.spyOn(api, "componentVersions")
    .mockResolvedValueOnce(catalogFixture())
    .mockResolvedValue({catalog_revision:1,saved_release_count:1,complete:true,fresh:true,retry_after_ms:2000,server_time:new Date().toISOString(),published_at:new Date().toISOString(),latest:null,refresh:{phase:"idle" as const,generation:1,attempts:1},
      latest_version: "1.6.4",
      versions: [{ version: "1.6.4" }],
      next_page: null,
    });
  const refresh = vi
    .spyOn(api, "refreshComponentVersions")
    .mockResolvedValue(catalogFixture({refresh:{phase:"queued",generation:2,attempts:0}}));
  await openGo();
  await waitFor(() => expect(refresh).toHaveBeenCalledWith("tools", "go",expect.anything(),expect.any(AbortSignal)));
  fireEvent.click(
    await screen.findByRole("option", { name: "1.6.4" }, { timeout: 4000 }),
  );
  expect(
    screen.getByRole("button", { name: "Version for Go: 1.6.4" }),
  ).toBeInTheDocument();
});
it("keeps the choice after terminal discovery failure and requests another attempt on Retry", async () => {
  const versions = vi
    .spyOn(api, "componentVersions")
    .mockResolvedValue(catalogFixture({refresh:{phase:"failed",generation:3,attempts:1,failure:{code:"upstream_denied",message:"Versions could not be refreshed. Your selection is unchanged."}}}));
  const refresh = vi
    .spyOn(api, "refreshComponentVersions")
    .mockResolvedValue(catalogFixture({refresh:{phase:"queued",generation:2,attempts:0}}));
  await openGo();
  await screen.findByText(
    "Versions could not be refreshed. Your selection is unchanged.",
  );
  expect(refresh).not.toHaveBeenCalled();
  expect(
    screen.getByRole("button", { name: "Version for Go: Latest" }),
  ).toBeInTheDocument();
  versions.mockResolvedValue({catalog_revision:1,saved_release_count:1,complete:true,fresh:true,retry_after_ms:2000,server_time:new Date().toISOString(),published_at:new Date().toISOString(),latest:null,refresh:{phase:"idle" as const,generation:1,attempts:1},
    latest_version: "1.6.4",
    versions: [{ version: "1.6.4" }],
    next_page: null,
  });
  fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  await waitFor(() => expect(refresh).toHaveBeenCalledWith("tools", "go",expect.anything(),expect.any(AbortSignal)));
  fireEvent.click(await screen.findByRole("option", { name: "1.6.4" }));
  expect(
    screen.getByRole("button", { name: "Version for Go: 1.6.4" }),
  ).toBeInTheDocument();
});

it("loads descriptions for saved catalog components when reopening their settings", async () => {
  const saved: EnvironmentProfile = {
    ...profile,
    id: "custom",
    name: "Formatter",
    definition: {
      tools: [{ id: "gofumpt", selector: { kind: "exact", version: "0.7.0" } }],
      services: [],
    },
  };
  vi.spyOn(api, "environmentProfiles").mockResolvedValue({
    profiles: [profile, saved],
    server_time: new Date().toISOString(),
  });
  const catalog = vi.spyOn(api, "components").mockResolvedValue({
    components: [
      {
        kind: "tools",
        short: "gofumpt",
        name: "gofumpt",
        symbol: "GO",
        description: "Go source formatter",
        purpose: "Available in the terminal",
      },
    ],
    next_page: null,
  });
  render(
    <MantineProvider>
      <EnvironmentProfiles opened selectedID="custom" onSelect={() => {}} />
    </MantineProvider>,
  );
  fireEvent.click(
    await screen.findByRole("button", { name: `Edit profile ${saved.name}` }),
  );
  fireEvent.click(screen.getByRole("button", { name: "Settings for gofumpt" }));
  expect(await screen.findByText("Go source formatter")).toBeVisible();
  expect(catalog).toHaveBeenCalledWith("gofumpt", 1, expect.any(AbortSignal));
});

it("keeps server and terminal client versions distinct in the unified summary", () => {
  render(
    <EnvironmentSummary
      definition={{
        tools: [{ id: "postgres", selector: { kind: "latest" } }],
        services: [{ id: "postgres", selector: { kind: "latest" } }],
      }}
      resolution={{
        workspace_image: "image",
        environment_fingerprint: "fingerprint",
        tools: [{ id: "postgres", version: "16.9" }],
        services: [
          { id: "postgres", version: "17.5", image: "postgres@sha256:test" },
        ],
      }}
    />,
  );
  expect(screen.getByText("psql · Latest (16.9)")).toBeVisible();
  expect(screen.getByText("PostgreSQL · Latest (17.5)")).toBeVisible();
});

it("keeps manual Retry while the previous release is admitted and only the candidate failed", async () => {
  const fallback = (profilesFixture as unknown as Record<string, EnvironmentProfile>).fallback;
  vi.spyOn(api, "environmentProfiles").mockResolvedValue({ profiles: [fallback], server_time: fallback.preparation!.observed_at });
  const retry = vi.spyOn(api, "retryEnvironmentProfile").mockResolvedValue({ profile: { ...fallback, preparation: { ...fallback.preparation!, state: "queued", can_retry: false } } });
  render(<MantineProvider><EnvironmentProfiles opened selectedID={fallback.id} onSelect={() => {}} /></MantineProvider>);
  await screen.findByText(/did not pass: Claude 2\.1\.316/);
  const button = screen.getByRole("button", { name: "Retry" });
  expect(button).toBeVisible();
  fireEvent.click(button);
  await waitFor(() => expect(retry).toHaveBeenCalledWith(expect.objectContaining({ id: fallback.id })));
});
