const nativeTimeout=window.setTimeout.bind(window);
// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MantineProvider } from "@mantine/core";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { api, APIError, type EnvironmentProfile } from "../../api";
import { AuthInterruption } from '../auth/authOutcome';
import { setAccessPhase } from '../auth/authContext';
import { EnvironmentProfiles } from "./EnvironmentProfiles";
import { loadedEnvironmentAction, options, setting } from "./wizard.test-utils";
import { ProfileEditor, startEditor } from "./ProfileEditor";

const fallback: EnvironmentProfile = { id: "default", name: "Default", revision: 1, status: "preparing", definition: { tools: [], services: [] } };
const custom: EnvironmentProfile = { ...fallback, id: "saved-id", name: "Task Tracker", revision: 7 };
const response = (profiles: EnvironmentProfile[]) => ({ profiles, server_time: new Date().toISOString() });
let poll: () => void;
vi.mock("../auth/AuthGate", () => ({ useAuthControls: () => ({ requestFresh: vi.fn() }) }));
beforeEach(() => {
 vi.spyOn(api,"apiConnections").mockResolvedValue({api_connections:[]});
  vi.stubGlobal("matchMedia", vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }));
  vi.spyOn(api, "environmentProfiles").mockResolvedValue(response([fallback, custom]));
  vi.spyOn(api, "archiveEnvironmentProfile").mockResolvedValue(undefined);
  const realInterval = nativeTimeout;
  vi.spyOn(window, "setTimeout").mockImplementation(((callback: () => void, delay?: number) => {
    if (delay === 2500) { poll = callback; return 12345; }
    return realInterval(callback, delay);
  }) as typeof window.setTimeout);
});
afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.unstubAllGlobals(); });
async function edit(onSelect = vi.fn()) {
  render(<MantineProvider><EnvironmentProfiles opened selectedID={custom.id} onSelect={onSelect} /></MantineProvider>);
  await loadedEnvironmentAction(`Edit profile ${custom.name}`);
  return onSelect;
}
const named = (name: string) => options().filter(option => option.querySelector("strong")?.textContent === name);
async function confirm() {
  fireEvent.click(screen.getByRole("button", { name: "Delete this profile" }));
  fireEvent.click(await screen.findByRole("button", { name: "Delete profile" }));
}
it("returns to the environment list without selecting the edited profile", async () => {
  const onSelect = vi.fn();
  render(<MantineProvider><EnvironmentProfiles opened selectedID={fallback.id} onSelect={onSelect} /></MantineProvider>);
  await loadedEnvironmentAction(`Edit profile ${custom.name}`);
  expect(screen.getByRole("textbox", { name: "Profile name" })).toHaveValue(custom.name);
  fireEvent.click(screen.getByRole("button", { name: "Back to New sandbox" }));
  expect(setting("Environment")).toHaveFocus();
  expect(onSelect).not.toHaveBeenCalledWith(expect.objectContaining({ id: custom.id }));
});

it("confirms the saved identity, preserves the renamed draft on Cancel and Escape, and returns trigger focus", async () => {
  await edit();
  fireEvent.change(screen.getByRole("textbox", { name: "Profile name" }), { target: { value: "Unsaved name" } });
  fireEvent.click(screen.getByRole("button", { name: "Delete this profile" }));
  const warning = "Delete “Task Tracker”? Existing sandboxes and their data will be kept.";
  expect(await screen.findByText(warning)).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Keep profile" }));
  expect(screen.getByRole("textbox", { name: "Profile name" })).toHaveValue("Unsaved name");
  await waitFor(() => expect(screen.getByRole("button", { name: "Delete this profile" })).toHaveFocus());
  fireEvent.click(screen.getByRole("button", { name: "Delete this profile" }));
  fireEvent.keyDown(await screen.findByRole("button", { name: "Keep profile" }), { key: "Escape" });
  await waitFor(() => expect(screen.queryByText(warning)).not.toBeInTheDocument());
  expect(screen.getByRole("textbox", { name: "Profile name" })).toHaveValue("Unsaved name");
  expect(api.archiveEnvironmentProfile).not.toHaveBeenCalled();
});
it("deletes the saved ID and revision, prevents conflicting actions, selects Default and fences a late list", async () => {
  const onSelect = await edit();
  let releaseList!: (value: ReturnType<typeof response>) => void;
  vi.mocked(api.environmentProfiles).mockImplementationOnce(() => new Promise(resolve => { releaseList = resolve; }));
  await act(async () => { poll(); });
  let releaseDelete!: () => void;
  vi.mocked(api.archiveEnvironmentProfile).mockImplementationOnce(() => new Promise(resolve => { releaseDelete = resolve; }));
  await confirm();
  expect(api.archiveEnvironmentProfile).toHaveBeenCalledWith(expect.objectContaining({ id: custom.id, revision: 7 }), expect.any(AbortSignal));
  expect(screen.queryByRole("button", { name: "Save changes" })).not.toBeInTheDocument();
  expect(screen.getByRole("button", { name: "Back to New sandbox" })).toBeDisabled();
  expect(screen.getByRole("button", { name: "Deleting…" })).toBeDisabled();
  await act(async () => { releaseDelete(); });
  await screen.findByRole("combobox", { name: "Environment" });
  expect(onSelect).toHaveBeenLastCalledWith(expect.objectContaining({ id: "default" }));
  await act(async () => { releaseList(response([fallback, custom])); });
  fireEvent.click(setting("Environment"));
  expect(named("Task Tracker")).toHaveLength(0);
  vi.mocked(api.environmentProfiles).mockResolvedValue(response([fallback, custom, { ...custom, id: "replacement" }]));
  await act(async () => { poll(); });
  expect(named("Task Tracker")).toHaveLength(1);
});
it("resolves a lost DELETE acknowledgement only through authoritative exact-ID absence", async () => {
  await edit();
  vi.mocked(api.archiveEnvironmentProfile).mockRejectedValueOnce(new Error("lost response"));
  vi.mocked(api.environmentProfiles).mockResolvedValueOnce(response([fallback, { ...custom, id: "reused-name" }]));
  await confirm();
  await screen.findByRole("combobox", { name: "Environment" });
  expect(screen.queryByRole("textbox", { name: "Profile name" })).not.toBeInTheDocument();
});
it("retains an unknown deletion after unavailable read-back and retries the same saved identity", async () => {
  await edit();
  vi.mocked(api.archiveEnvironmentProfile).mockRejectedValueOnce(new Error("lost response"));
  vi.mocked(api.environmentProfiles).mockRejectedValueOnce(new APIError({ status: 503, code: "temporary_unavailable", body: {}, message: "unavailable" }));
  await confirm();
  expect(await screen.findByText("Profile deletion could not be confirmed. Try again.")).toHaveAttribute("role", "alert");
  expect(screen.getByRole("textbox", { name: "Profile name" })).toHaveValue("Task Tracker");
  await waitFor(() => expect(screen.getByRole("button", { name: "Delete this profile" })).toBeEnabled());
  await act(async () => { poll(); });
  expect(screen.getByRole("alert")).toHaveTextContent("The profile is still present. Review it and delete it again");
  await confirm();
  await screen.findByRole("combobox", { name: "Environment" });
  expect(vi.mocked(api.archiveEnvironmentProfile).mock.calls.map(call => [call[0].id, call[0].revision])).toEqual([[custom.id, 7], [custom.id, 7]]);
});
it("resolves same-revision Retry after an earlier lost acknowledgement even when DELETE returns conflict", async () => {
  await edit();
  vi.mocked(api.archiveEnvironmentProfile).mockRejectedValueOnce(new Error("lost response"));
  vi.mocked(api.environmentProfiles).mockRejectedValueOnce(new Error("read unavailable"));
  await confirm();
  await screen.findByRole("alert");
  await waitFor(() => expect(screen.getByRole("button", { name: "Delete this profile" })).toBeEnabled());
  vi.mocked(api.archiveEnvironmentProfile).mockRejectedValueOnce(new APIError({ status: 409, code: "profile_revision_conflict", body: {}, message: "already archived" }));
  vi.mocked(api.environmentProfiles).mockResolvedValueOnce(response([fallback]));
  await confirm();
  await screen.findByRole("combobox", { name: "Environment" });
  expect(vi.mocked(api.archiveEnvironmentProfile).mock.calls.map(call => call[0].revision)).toEqual([7, 7]);
});
it("offers explicit reload after conflict without deleting the unreviewed revision", async () => {
  await edit();
  fireEvent.change(screen.getByRole("textbox", { name: "Profile name" }), { target: { value: "Local draft" } });
  vi.mocked(api.archiveEnvironmentProfile).mockRejectedValueOnce(new APIError({ status: 409, code: "profile_revision_conflict", body: {}, message: "changed" }));
  vi.mocked(api.environmentProfiles).mockResolvedValueOnce(response([fallback, { ...custom, revision: 8, name: "Remote name" }]));
  await confirm();
  const reload = await screen.findByRole("button", { name: "Reload current profile" });
  expect(screen.getByRole("textbox", { name: "Profile name" })).toHaveValue("Local draft");
  expect(vi.mocked(api.archiveEnvironmentProfile).mock.calls[0][0].revision).toBe(7);
  await waitFor(() => expect(reload).toBeEnabled());
  fireEvent.click(reload);
  expect(screen.getByRole("textbox", { name: "Profile name" })).toHaveValue("Remote name");
});
it("bounds an unresponsive DELETE and unresponsive authoritative read-back without claiming removal", async () => {
  await edit();
  const deadlines: (() => void)[] = [];
  const realTimeout = nativeTimeout;
  vi.spyOn(window, "setTimeout").mockImplementation(((callback: () => void, delay?: number) => {
    if (delay === 5000) { deadlines.push(callback); return 54321; }
    return realTimeout(callback, delay);
  }) as typeof window.setTimeout);
  vi.mocked(api.archiveEnvironmentProfile).mockImplementationOnce(() => new Promise(() => {}));
  vi.mocked(api.environmentProfiles).mockImplementationOnce(() => new Promise(() => {}));
  await confirm();
  expect(deadlines).toHaveLength(1);
  await act(async () => { deadlines[0](); });
  expect(vi.mocked(api.archiveEnvironmentProfile).mock.calls[0][1]?.aborted).toBe(true);
  expect(deadlines).toHaveLength(2);
  await act(async () => { deadlines[1](); });
  expect(await screen.findByText(/Profile deletion could not be confirmed/)).toHaveAttribute("role", "alert");
  expect(screen.getByRole("textbox", { name: "Profile name" })).toHaveValue("Task Tracker");
});
it("conflicts preserve the reviewed revision and never reload Default into a missing custom editor", async () => {
  await edit();
  vi.mocked(api.archiveEnvironmentProfile).mockRejectedValueOnce(new APIError({ status: 409, code: "profile_revision_conflict", body: {}, message: "changed" }));
  await confirm();
  expect(await screen.findByText(/Reload it before deleting/)).toHaveAttribute("role", "alert");
  vi.mocked(api.environmentProfiles).mockResolvedValueOnce(response([fallback]));
  await act(async () => { poll(); });
  expect(screen.queryByRole("button", { name: "Reload current profile" })).not.toBeInTheDocument();
  expect(screen.getByRole("textbox", { name: "Profile name" })).toHaveValue("Task Tracker");
});
it.each([false, true])("omits deletion for new/Default editors (saved=%s)", saved => {
  render(<MantineProvider><ProfileEditor editor={startEditor(fallback, saved)} onChange={() => {}} onSave={() => {}} saving={false} onReload={() => {}} onDelete={async () => {}} /></MantineProvider>);
  expect(screen.queryByRole("button", { name: "Delete this profile" })).not.toBeInTheDocument();
});

it('does not classify an auth-rejected DELETE as unknown or replay it after recovery', async () => {
  await edit();
  const reads = vi.mocked(api.environmentProfiles).mock.calls.length;
  vi.mocked(api.archiveEnvironmentProfile).mockRejectedValueOnce(new AuthInterruption('required', new APIError({ status: 403, code: 'mfa_required', requestID: 'auth-delete-reference', body: {}, message: 'Verify' })));
  await confirm();
  await waitFor(() => expect(screen.getByRole('button', { name: 'Delete this profile' })).toBeEnabled());
  expect(vi.mocked(api.environmentProfiles).mock.calls).toHaveLength(reads);
  expect(screen.queryByText(/Profile deletion could not be confirmed/)).not.toBeInTheDocument();
  await act(async () => { setAccessPhase('recheck_required'); setAccessPhase('ready'); });
  await act(async () => { poll(); });
  expect(screen.queryByText(/could not be confirmed/)).not.toBeInTheDocument();
  expect(api.archiveEnvironmentProfile).toHaveBeenCalledTimes(1);
  expect(screen.getByRole('textbox', { name: 'Profile name' })).toHaveValue('Task Tracker');
});

it('reconciles a truly unknown DELETE through fresh reads after MFA without repeating deletion', async () => {
  await edit();
  vi.mocked(api.archiveEnvironmentProfile).mockRejectedValueOnce(new TypeError('lost acknowledgement'));
  vi.mocked(api.environmentProfiles).mockRejectedValueOnce(new AuthInterruption('required'));
  await confirm();
  expect(await screen.findByText(/Profile deletion could not be confirmed/)).toHaveAttribute('role', 'alert');
  vi.mocked(api.environmentProfiles).mockResolvedValue(response([fallback]));
  await act(async () => { setAccessPhase('recheck_required'); });
  await act(async () => { setAccessPhase('ready'); });
  await waitFor(() => expect(screen.queryByText(/could not be confirmed/)).not.toBeInTheDocument());
  fireEvent.click(screen.getByRole('button', { name: 'Back to New sandbox' }));
  await screen.findByRole('combobox', { name: 'Environment' });
  expect(api.archiveEnvironmentProfile).toHaveBeenCalledTimes(1);
  fireEvent.click(setting('Environment'));
  expect(options()).not.toHaveLength(0);
  expect(named(custom.name)).toHaveLength(0);
});

it('does not treat a malformed refresh as authoritative absence for an unknown DELETE', async () => {
  await edit();
  vi.mocked(api.archiveEnvironmentProfile).mockRejectedValueOnce(new TypeError('lost acknowledgement'));
  vi.mocked(api.environmentProfiles).mockRejectedValueOnce(new Error('read unavailable'));
  await confirm();
  expect(await screen.findByText(/Profile deletion could not be confirmed/)).toHaveAttribute('role', 'alert');
  vi.mocked(api.environmentProfiles).mockResolvedValueOnce({ server_time: new Date().toISOString() } as any);
  await act(async () => { poll(); });
  expect(screen.getByRole('alert')).toHaveTextContent('Profile deletion could not be confirmed');
  vi.mocked(api.environmentProfiles).mockResolvedValueOnce(response([fallback]));
  await act(async () => { poll(); });
  expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  expect(api.archiveEnvironmentProfile).toHaveBeenCalledTimes(1);
});
