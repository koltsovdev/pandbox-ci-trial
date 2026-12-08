// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { MantineProvider } from "@mantine/core";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { api, APIError, type APIConnection, type EnvironmentProfile } from "../../api";
import { AuthControlsContext, type AuthControls } from "../auth/AuthControls";
import { setAccessPhase } from "../auth/authContext";
import { APIConnectionsPanel } from "./APIConnectionsPanel";

const connection: APIConnection = { id:"api-"+"1".repeat(32),name:"Private API",base_url:"https://api.internal/api/",documentation:"Use Bearer {{TOKEN}}",token_configured:true,revision:1,created_at:"2026-10-30T00:00:00Z",updated_at:"2026-10-30T00:00:00Z" };
const profile: EnvironmentProfile = { id:"default",name:"Default",revision:7,status:"ready",definition:{tools:[],services:[]},api_connections_revision:2,api_connection_ids:[] };
const controls: AuthControls = { logout:vi.fn(),secureAccount:vi.fn(),disableMFA:vi.fn(),regenerateRecoveryCodes:vi.fn(),mfaOperationBusy:false,mfaOperationError:"",requestFresh:vi.fn(),resumeAfterMFA:vi.fn() };
const renderPanel = () => render(<AuthControlsContext.Provider value={controls}><APIConnectionsPanel /></AuthControlsContext.Provider>, { wrapper: MantineProvider });
beforeEach(()=>{
 vi.stubGlobal("matchMedia", vi.fn().mockReturnValue({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }));
 setAccessPhase("ready");
 vi.spyOn(api,"apiConnections").mockResolvedValue({api_connections:[connection]});
 vi.spyOn(api,"environmentProfiles").mockResolvedValue({profiles:[profile,{...profile,id:"custom",name:"Custom"}],server_time:new Date().toISOString()});
});
afterEach(()=>{cleanup();vi.unstubAllGlobals();vi.restoreAllMocks();vi.clearAllMocks();});

it("saves metadata and explicit All profiles in one operation without requesting fresh auth",async()=>{
 const saved=vi.spyOn(api,"saveAPIConnection").mockResolvedValue({api_connection:{...connection,revision:2}});
 const assign=vi.spyOn(api,"assignAPIConnections");
 renderPanel();fireEvent.click(await screen.findByRole("button",{name:"Private API"}));
 fireEvent.click(screen.getByRole("button",{name:"Edit"}));
 expect(screen.queryByLabelText("Token")).not.toBeInTheDocument();
 expect(screen.getByText("Credentials saved")).toBeVisible();
 expect(screen.getByLabelText("Description")).toHaveValue("Use Bearer {{TOKEN}}");
 fireEvent.change(screen.getByLabelText("Name"),{target:{value:"Renamed"}});
 fireEvent.click(screen.getByRole("checkbox",{name:"All profiles"}));
 expect(screen.getByRole("checkbox",{name:"Default"})).toBeChecked();expect(screen.getByRole("checkbox",{name:"Custom"})).toBeChecked();
 fireEvent.click(screen.getByRole("button",{name:"Save connection"}));
 await waitFor(()=>expect(saved).toHaveBeenCalledWith(connection.id,expect.objectContaining({name:"Renamed",expected_revision:1,token:undefined,profile_changes:[{profile_id:"default",selected:true},{profile_id:"custom",selected:true}]})));
 expect(await screen.findByText("Connected")).toBeVisible();expect(assign).not.toHaveBeenCalled();expect(controls.requestFresh).not.toHaveBeenCalled();
 fireEvent.click(screen.getByRole("button",{name:"Add API connection"}));
 expect(screen.getByLabelText("Token")).toBeRequired();expect(screen.getAllByRole("textbox")).toHaveLength(3);
 expect(screen.getByRole("checkbox",{name:"All profiles"})).not.toBeChecked();
 fireEvent.change(screen.getByLabelText("Description"),{target:{value:"α".repeat(16385)}});
 expect(screen.getByRole("button",{name:"Save connection"})).toBeDisabled();expect(screen.getByRole("alert")).toHaveTextContent("at most 32 KiB");
});
it("deletes the reviewed ID/revision with an explicit global revocation confirmation",async()=>{
 const remove=vi.spyOn(api,"deleteAPIConnection").mockResolvedValue();
 renderPanel();fireEvent.click(await screen.findByRole("button",{name:"Private API"}));
 fireEvent.click(screen.getByRole("button",{name:"Edit"}));
 fireEvent.click(screen.getByRole("button",{name:"Delete connection"}));
 const confirmation=screen.getByRole("dialog",{name:"Delete API connection"});expect(confirmation).toHaveTextContent("Sandboxes will lose access for new requests");expect(remove).not.toHaveBeenCalled();
 fireEvent.click(within(confirmation).getByRole("button",{name:"Delete connection"}));
 await waitFor(()=>expect(remove).toHaveBeenCalledWith(connection));expect(await screen.findByText("No API connections configured.")).toBeVisible();
});
it("rebases the draft and profile selection after 409, Reload, Save",async()=>{
 const saved=vi.spyOn(api,"saveAPIConnection").mockRejectedValueOnce(new APIError({status:409,code:"api_connection_conflict",body:{},message:"Settings changed"})).mockResolvedValueOnce({api_connection:{...connection,revision:4}});
 renderPanel();fireEvent.click(await screen.findByRole("button",{name:"Private API"}));fireEvent.click(screen.getByRole("button",{name:"Edit"}));
 fireEvent.change(screen.getByLabelText("Name"),{target:{value:"Stale draft"}});fireEvent.click(screen.getByRole("button",{name:"Save connection"}));
 await screen.findByText(/Settings changed/);
 vi.mocked(api.apiConnections).mockResolvedValue({api_connections:[{...connection,name:"Current name",revision:3}]});
 vi.mocked(api.environmentProfiles).mockResolvedValue({profiles:[{...profile,api_connection_ids:[connection.id]}],server_time:new Date().toISOString()});
 fireEvent.click(screen.getByRole("button",{name:"Reload connections"}));
 await waitFor(()=>expect(screen.getByLabelText("Name")).toHaveValue("Current name"));expect(screen.queryByRole("alert")).not.toBeInTheDocument();expect(screen.getByRole("checkbox",{name:"Default"})).toBeChecked();
 fireEvent.click(screen.getByRole("button",{name:"Save connection"}));await waitFor(()=>expect(saved).toHaveBeenLastCalledWith(connection.id,expect.objectContaining({expected_revision:3,name:"Current name"})));
});
it("rereads partial bulk saves and renders the assigned profile names",async()=>{
 vi.spyOn(api,"saveAPIConnection").mockRejectedValue(new APIError({status:503,code:"api_assignment_failed",body:{},message:'Assignments for profile "Custom" could not be saved'}));
 renderPanel();fireEvent.click(await screen.findByRole("button",{name:"Private API"}));fireEvent.click(screen.getByRole("button",{name:"Edit"}));
 vi.mocked(api.environmentProfiles).mockResolvedValue({profiles:[{...profile,api_connection_ids:[connection.id]}],server_time:new Date().toISOString()});
 fireEvent.click(screen.getByRole("button",{name:"Save connection"}));
 await screen.findByRole("alert");
 fireEvent.click(screen.getByRole("button",{name:"Private API"}));
 expect(await within(screen.getByRole("article")).findByText("Default")).toBeVisible();expect(screen.getByRole("alert")).toHaveTextContent('profile "Custom"');expect(screen.queryByLabelText("Token")).not.toBeInTheDocument();
});
it("can retry the initial list failure",async()=>{
 vi.mocked(api.apiConnections).mockRejectedValueOnce(new Error("List unavailable"));renderPanel();
 fireEvent.click(await screen.findByRole("button",{name:"Reload connections"}));expect(await screen.findByText("Private API")).toBeVisible();expect(screen.queryByRole("alert")).not.toBeInTheDocument();
});

it("preserves a concurrent assignment on a metadata-only save",async()=>{
 const concurrent={...profile,api_connection_ids:[connection.id],api_connections_revision:3};
 const saved=vi.spyOn(api,"saveAPIConnection").mockImplementation(async(_id,input)=>{
  expect(input).not.toHaveProperty("profile_ids");expect(input).not.toHaveProperty("profile_changes");
  vi.mocked(api.environmentProfiles).mockResolvedValue({profiles:[concurrent],server_time:new Date().toISOString()});
  return {api_connection:{...connection,name:input.name,revision:2}};
 });
 renderPanel();fireEvent.click(await screen.findByRole("button",{name:"Private API"}));fireEvent.click(screen.getByRole("button",{name:"Edit"}));
 fireEvent.change(screen.getByLabelText("Name"),{target:{value:"Renamed"}});fireEvent.click(screen.getByRole("button",{name:"Save connection"}));
 expect(await within(screen.getByRole("article")).findByText("Default")).toBeVisible();expect(saved).toHaveBeenCalledTimes(1);
});

it("submits only explicitly changed profile memberships",async()=>{
 vi.mocked(api.environmentProfiles).mockResolvedValue({profiles:[{...profile,api_connection_ids:[connection.id]},{...profile,id:"custom",name:"Custom"}],server_time:new Date().toISOString()});
 const saved=vi.spyOn(api,"saveAPIConnection").mockResolvedValue({api_connection:connection});
 renderPanel();fireEvent.click(await screen.findByRole("button",{name:"Private API"}));fireEvent.click(screen.getByRole("button",{name:"Edit"}));
 fireEvent.click(screen.getByRole("checkbox",{name:"Custom"}));fireEvent.click(screen.getByRole("button",{name:"Save connection"}));
 await waitFor(()=>expect(saved).toHaveBeenCalledWith(connection.id,expect.objectContaining({profile_changes:[{profile_id:"custom",selected:true}]})));
 expect(saved.mock.calls[0][1]).not.toHaveProperty("profile_ids");
});

it.each([400,503])("keeps the entire draft after a preflight rejection (%s)",async status=>{
 vi.spyOn(api,"saveAPIConnection").mockRejectedValue(new APIError({status,code:"api_assignment_rejected",body:{},message:'Profile "Default" could not be checked. Nothing was saved'}));
 renderPanel();fireEvent.click(await screen.findByRole("button",{name:"Private API"}));fireEvent.click(screen.getByRole("button",{name:"Add API connection"}));
 fireEvent.change(screen.getByLabelText("Name"),{target:{value:"Draft name"}});fireEvent.change(screen.getByLabelText("Service URL"),{target:{value:"https://service.example/"}});
 fireEvent.change(screen.getByLabelText("Token"),{target:{value:"private-draft-token"}});fireEvent.change(screen.getByLabelText("Description"),{target:{value:"Draft documentation"}});
 fireEvent.click(screen.getByRole("checkbox",{name:"Default"}));fireEvent.click(screen.getByRole("button",{name:"Save connection"}));
 expect(await screen.findByRole("alert")).toHaveTextContent("Nothing was saved");expect(screen.getByLabelText("Name")).toHaveValue("Draft name");expect(screen.getByLabelText("Service URL")).toHaveValue("https://service.example/");
 expect(screen.getByLabelText("Token")).toHaveValue("private-draft-token");expect(screen.getByLabelText("Description")).toHaveValue("Draft documentation");expect(screen.getByRole("checkbox",{name:"Default"})).toBeChecked();
});

it("keeps the ID, metadata and profile assignment when disconnecting and saving a replacement token", async () => {
  const initial: APIConnection = { ...connection, state: "connected_with_error", problem: "upstream_authentication_failed" };
  const cleared: APIConnection = { ...connection, token_configured: false, state: "disconnected", revision: 2 };
  vi.mocked(api.apiConnections).mockResolvedValue({ api_connections: [initial] });
  vi.mocked(api.environmentProfiles).mockResolvedValue({
    profiles: [{ ...profile, api_connection_ids: [connection.id] }], server_time: new Date().toISOString(),
  });
  const disconnect = vi.spyOn(api, "disconnectAPIConnection").mockRejectedValue(new TypeError("Could not confirm disconnect"));
  const restored = { ...connection, state: "connected" as const, revision: 3 };
  const save = vi.spyOn(api, "saveAPIConnection").mockImplementation(async () => {
    vi.mocked(api.apiConnections).mockResolvedValue({ api_connections: [restored] });
    return { api_connection: restored };
  });
  const remove = vi.spyOn(api, "deleteAPIConnection");
  renderPanel();
  fireEvent.click(await screen.findByRole("button", { name: connection.name }));
  fireEvent.click(screen.getByRole("button", { name: "Edit" }));
  const editor = screen.getByRole("dialog", { name: "Edit API connection" });
  expect(within(editor).getByText("Connected with an error")).toBeVisible();
  expect(within(editor).getByText(/service rejected authorization/)).toBeVisible();
  expect(within(editor).queryByLabelText("Token")).not.toBeInTheDocument();
  fireEvent.click(within(editor).getByRole("button", { name: "Disconnect" }));
  const confirmation = screen.getByRole("dialog", { name: "Disconnect API connection?" });
  expect(confirmation).toHaveTextContent(/connection ID, and profile assignments stay/);
  const confirm = within(confirmation).getByRole("button", { name: "Disconnect" });
  fireEvent.click(confirm);
  expect(await within(confirmation).findByRole("alert")).toHaveTextContent("Could not confirm disconnect");
  expect(screen.queryByLabelText("Token")).not.toBeInTheDocument();

  vi.mocked(api.apiConnections).mockResolvedValue({ api_connections: [cleared] });
  fireEvent.click(confirm);
  const token = await screen.findByLabelText("Token");
  expect(token).toHaveAttribute("type", "password");
  const reconnect = screen.getByRole("dialog", { name: "Edit API connection" });
  expect(within(reconnect).getByText("Disconnected")).toBeVisible();
  expect(within(reconnect).getByLabelText("Name")).toHaveValue(connection.name);
  expect(within(reconnect).getByLabelText("Service URL")).toHaveValue(connection.base_url);
  expect(within(reconnect).getByLabelText("Description")).toHaveValue(connection.documentation);
  expect(within(reconnect).getByRole("checkbox", { name: "Default" })).toBeChecked();
  fireEvent.change(token, { target: { value: "replacement-token-fixture" } });
  fireEvent.click(within(reconnect).getByRole("button", { name: "Save connection" }));
  await waitFor(() => expect(save).toHaveBeenCalledWith(connection.id, expect.objectContaining({
    expected_revision: 2, token: "replacement-token-fixture",
  })));
  expect(save.mock.calls[0][1]).not.toHaveProperty("profile_changes");
  expect(disconnect).toHaveBeenCalledTimes(2);
  expect(remove).not.toHaveBeenCalled();
  const row = screen.getByRole("article", { name: connection.name });
  expect(await within(row).findByText(connection.id)).toBeVisible();
  expect(within(row).getByText("Default")).toBeVisible();
});
