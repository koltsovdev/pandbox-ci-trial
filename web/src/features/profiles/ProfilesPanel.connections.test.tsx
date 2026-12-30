// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MantineProvider } from "@mantine/core";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { api, APIError, type APIConnection, type EnvironmentProfile } from "../../api";
import { invalidateIdentity, setAccessPhase } from "../auth/authContext";
import { ProfilesPanel } from "./ProfilesPanel";

const connection: APIConnection = {id:"api-"+"1".repeat(32),name:"Private API",base_url:"https://api.example/",documentation:"Docs",token_configured:true,revision:1,created_at:"",updated_at:""};
const resolution = {workspace_image:"image",environment_fingerprint:"ready",tools:[],services:[]};
const profile: EnvironmentProfile = {id:"custom",name:"Custom",revision:7,status:"ready",definition:{tools:[],services:[]},ready:resolution,desired:resolution,api_connections_revision:2,api_connection_ids:[]};
beforeEach(()=>{
 invalidateIdentity();setAccessPhase("ready");
 vi.stubGlobal("matchMedia",vi.fn().mockReturnValue({matches:false,addEventListener:vi.fn(),removeEventListener:vi.fn()}));
 vi.spyOn(api,"apiConnections").mockResolvedValue({api_connections:[connection]});
 vi.spyOn(api,"environmentProfiles").mockResolvedValue({profiles:[{...profile,id:"default",name:"Default"},profile],server_time:new Date().toISOString()});
 vi.spyOn(api,"preparationQueue").mockResolvedValue({configured_concurrency:2,effective_concurrency:2,configured_revision:1,effective_revision:1,active_count:0,available_count:2,queued_count:0,worker_state:"ready",observed_at:new Date().toISOString(),revision:1});
});
afterEach(()=>{cleanup();vi.restoreAllMocks();vi.unstubAllGlobals()});
async function edit(name="Custom") {
 const row=await screen.findByRole("article",{name});expect(within(row).queryByRole("checkbox")).not.toBeInTheDocument();
 const disclosure=within(row).getByRole("button",{name});
 if(disclosure.getAttribute("aria-expanded")==="false")fireEvent.click(disclosure);
 fireEvent.click(within(row).getByRole("button",{name:"Edit"}));
 return await screen.findByRole("checkbox",{name:"Private API"});
}
it("keeps assignments in the draft, warns before discarding, and loads the list once for the panel",async()=>{
 const assign=vi.spyOn(api,"assignAPIConnections");const dirty=vi.fn();render(<MantineProvider><ProfilesPanel onDirtyChange={dirty} /></MantineProvider>);
 fireEvent.click(await edit());await waitFor(()=>expect(dirty).toHaveBeenLastCalledWith(true));
 fireEvent.click(screen.getByRole("button",{name:"Cancel"}));expect(screen.getByRole("alert")).toHaveTextContent("Discard your profile changes?");expect(assign).not.toHaveBeenCalled();
 fireEvent.click(screen.getByRole("button",{name:"Keep editing"}));expect(screen.getByRole("checkbox",{name:"Private API"})).toBeChecked();
 fireEvent.click(screen.getByRole("button",{name:"Cancel"}));fireEvent.click(screen.getByRole("button",{name:"Discard changes"}));await edit();expect(screen.getByRole("checkbox",{name:"Private API"})).not.toBeChecked();expect(api.apiConnections).toHaveBeenCalledTimes(1);
});
it.each(["Custom","Default"])("saves %s assignments without environment PUT or preparation",async name=>{
 const assign=vi.spyOn(api,"assignAPIConnections").mockImplementation(async(id)=>({profile:{...profile,id,name,api_connection_ids:[connection.id],api_connections_revision:3}}));const update=vi.spyOn(api,"updateEnvironmentProfile");const retry=vi.spyOn(api,"retryEnvironmentProfile");
 render(<MantineProvider><ProfilesPanel /></MantineProvider>);fireEvent.click(await edit(name));fireEvent.click(screen.getByRole("button",{name: "Save changes"}));
 await waitFor(()=>expect(assign).toHaveBeenCalledWith(name==="Default"?"default":"custom",2,[connection.id]));expect(update).not.toHaveBeenCalled();expect(retry).not.toHaveBeenCalled();expect(within(await screen.findByRole("article",{name})).getByRole("button",{name})).toHaveAccessibleDescription("Ready");
});
it("retries assignments after a metadata save succeeds without resubmitting a stale profile revision",async()=>{
 const update=vi.spyOn(api,"updateEnvironmentProfile").mockResolvedValue({profile:{...profile,name:"Renamed",revision:8}});
 const assign=vi.spyOn(api,"assignAPIConnections").mockRejectedValueOnce(new APIError({status:503,code:"api_connections_unavailable",body:{},message:"Unavailable"})).mockResolvedValueOnce({profile:{...profile,name:"Renamed",revision:8,api_connection_ids:[connection.id],api_connections_revision:3}});
 render(<MantineProvider><ProfilesPanel /></MantineProvider>);fireEvent.click(await edit());fireEvent.change(screen.getByRole("textbox",{name:"Profile name"}),{target:{value:"Renamed"}});fireEvent.click(screen.getByRole("button",{name: "Save changes"}));
 await screen.findByText("Unavailable");expect(screen.getByRole("checkbox",{name:"Private API"})).toBeChecked();fireEvent.click(screen.getByRole("button",{name: "Save changes"}));await waitFor(()=>expect(assign).toHaveBeenCalledTimes(2));expect(update).toHaveBeenCalledTimes(1);
});

it("keeps concurrent assignments when only profile metadata is edited",async()=>{
 const updated={...profile,name:"Renamed",revision:8,api_connection_ids:[connection.id],api_connections_revision:3};
 vi.spyOn(api,"updateEnvironmentProfile").mockResolvedValue({profile:updated});const assign=vi.spyOn(api,"assignAPIConnections");
 render(<MantineProvider><ProfilesPanel /></MantineProvider>);await edit();fireEvent.change(screen.getByRole("textbox",{name:"Profile name"}),{target:{value:"Renamed"}});fireEvent.click(screen.getByRole("button",{name: "Save changes"}));
 await screen.findByRole("article",{name:"Renamed"});expect(assign).not.toHaveBeenCalled();
});
it("retains the reviewed assignment revision and offers reload on an independent assignment conflict",async()=>{
 const updated={...profile,name:"Renamed",revision:8,api_connection_ids:["api-"+"2".repeat(32)],api_connections_revision:3};
 vi.spyOn(api,"updateEnvironmentProfile").mockResolvedValue({profile:updated});const assign=vi.spyOn(api,"assignAPIConnections").mockRejectedValue(new APIError({status:409,code:"api_connection_conflict",body:{},message:"Reload before saving"}));
 render(<MantineProvider><ProfilesPanel /></MantineProvider>);fireEvent.click(await edit());fireEvent.change(screen.getByRole("textbox",{name:"Profile name"}),{target:{value:"Renamed"}});
 vi.mocked(api.environmentProfiles).mockResolvedValue({profiles:[updated],server_time:new Date().toISOString()});fireEvent.click(screen.getByRole("button",{name: "Save changes"}));
 await waitFor(()=>expect(assign).toHaveBeenCalledWith("custom",2,[connection.id]));await waitFor(()=>expect(screen.getByRole("button",{name:"Reload current profile"})).toBeVisible());expect(screen.getByRole("checkbox",{name:"Private API"})).toBeChecked();
});
it("saves a definition-only edit while the connection list failed, without an assignment write",async()=>{
 vi.mocked(api.apiConnections).mockRejectedValue(new APIError({status:503,code:"api_connections_unavailable",body:{},message:"Connections unavailable"}));
 const withAssignment={...profile,api_connection_ids:[connection.id]};
 vi.mocked(api.environmentProfiles).mockResolvedValue({profiles:[{...profile,id:"default",name:"Default"},withAssignment],server_time:new Date().toISOString()});
 const update=vi.spyOn(api,"updateEnvironmentProfile").mockResolvedValue({profile:{...withAssignment,name:"Renamed",revision:8}});const assign=vi.spyOn(api,"assignAPIConnections");
 render(<MantineProvider><ProfilesPanel /></MantineProvider>);
 const custom=within(await screen.findByRole("article",{name:"Custom"}));
 fireEvent.click(custom.getByRole("button",{name:"Custom"}));
 fireEvent.click(custom.getByRole("button",{name:"Edit"}));
 const dialog=await screen.findByRole("dialog",{name:"Edit profile"});
 await within(dialog).findByText(/Connections unavailable/);
 fireEvent.change(within(dialog).getByRole("textbox",{name:"Profile name"}),{target:{value:"Renamed"}});
 const save=screen.getByRole("button",{name:"Save changes"});expect(save).toBeEnabled();fireEvent.click(save);
 await waitFor(()=>expect(update).toHaveBeenCalledTimes(1));await screen.findByRole("article",{name:"Renamed"});expect(assign).not.toHaveBeenCalled();
});

const defaultProfile: EnvironmentProfile = {...profile,id:"default",name:"Default",revision:1,
 definition:{tools:[{id:"codex",selector:{kind:"latest"}},{id:"gitlab-cli",selector:{kind:"latest"}}],services:[]}};
const created: EnvironmentProfile = {...profile,id:"backend",name:"Backend",revision:1,definition:defaultProfile.definition,api_connections_revision:0,api_connection_ids:[]};
const assigned = {...created,api_connection_ids:[connection.id],api_connections_revision:1};

async function createWithConnection() {
 vi.mocked(api.environmentProfiles).mockResolvedValue({profiles:[defaultProfile,profile],server_time:new Date().toISOString()});
 render(<MantineProvider><ProfilesPanel /></MantineProvider>);
 await screen.findByRole("article",{name:"Default"});
 fireEvent.click(screen.getByRole("button",{name:"Create profile"}));
 const dialog=await screen.findByRole("dialog",{name:"Create profile"});
 const connections=within(dialog).getByRole("region",{name:"New profile: API connections"});
 fireEvent.change(within(dialog).getByRole("textbox",{name:"Profile name"}),{target:{value:"Backend"}});
 fireEvent.click(within(connections).getByRole("checkbox",{name:"Private API"}));
 fireEvent.click(within(dialog).getByRole("button",{name:"Save and prepare"}));
 return dialog;
}

it("creates a profile with API connections: one create, then the assignment at revision 0",async()=>{
 const create=vi.spyOn(api,"createEnvironmentProfile").mockResolvedValue({profile:created});
 const assign=vi.spyOn(api,"assignAPIConnections").mockResolvedValue({profile:assigned});
 await createWithConnection();
 expect(await screen.findByText("Backend saved. Environment preparation requested.")).toHaveAttribute("role","status");
 expect(create).toHaveBeenCalledTimes(1);expect(create).toHaveBeenCalledWith("Backend",expect.objectContaining({tools:defaultProfile.definition.tools}));
 expect(assign).toHaveBeenCalledTimes(1);expect(assign).toHaveBeenCalledWith("backend",0,[connection.id]);
 expect(await edit("Backend")).toBeChecked();
});

it("keeps one profile when its assignment fails after create, and Save retries only the assignment",async()=>{
 const create=vi.spyOn(api,"createEnvironmentProfile").mockResolvedValue({profile:created});
 const update=vi.spyOn(api,"updateEnvironmentProfile");
 const assign=vi.spyOn(api,"assignAPIConnections").mockRejectedValueOnce(new APIError({status:503,code:"api_connections_unavailable",body:{},message:"Unavailable"}))
  .mockResolvedValueOnce({profile:assigned});
 await createWithConnection();
 const dialog=await screen.findByRole("dialog",{name:"Edit profile"});
 expect(await within(dialog).findByRole("alert")).toHaveTextContent("Backend was created, but its API connections were not saved: Unavailable");
 expect(within(dialog).getByRole("textbox",{name:"Profile name"})).toHaveValue("Backend");
 expect(within(dialog).getByRole("checkbox",{name:"Private API"})).toBeChecked();
 expect(screen.getAllByRole("article",{name:"Backend"})).toHaveLength(1);
 fireEvent.click(within(dialog).getByRole("button",{name:"Cancel"}));
 expect(within(dialog).getByText("Discard your profile changes?")).toBeInTheDocument();
 fireEvent.click(within(dialog).getByRole("button",{name:"Keep editing"}));
 fireEvent.click(within(dialog).getByRole("button",{name:"Save changes"}));
 expect(await screen.findByText("Backend saved. Environment preparation requested.")).toHaveAttribute("role","status");
 expect(assign).toHaveBeenCalledTimes(2);expect(assign).toHaveBeenLastCalledWith("backend",0,[connection.id]);
 expect(create).toHaveBeenCalledTimes(1);expect(update).not.toHaveBeenCalled();
 expect(screen.getAllByRole("article",{name:"Backend"})).toHaveLength(1);
});

it("opens Default as a system profile with fixed components, editable connections and Create based on Default",async()=>{
 vi.mocked(api.environmentProfiles).mockResolvedValue({profiles:[defaultProfile,profile],server_time:new Date().toISOString()});
 render(<MantineProvider><ProfilesPanel /></MantineProvider>);
 const checkbox=await edit("Default");
 const dialog=screen.getByRole("dialog",{name:"Default"});
 expect(within(dialog).queryByRole("textbox",{name:"Profile name"})).not.toBeInTheDocument();
 expect(within(dialog).getByRole("list",{name:"Default components"})).toHaveTextContent(/Codex.*GitLab CLI/);
 expect(within(dialog).getByText("Pandbox maintains Default's components and keeps them up to date. To change them, create a profile based on Default.")).toBeInTheDocument();
 for (const name of [/^Remove /,/^Version for /,/^Settings for /,"+ Add component","Delete this profile"])
  expect(within(dialog).queryByRole("button",{name})).not.toBeInTheDocument();
 expect(within(dialog).getByRole("button",{name:"Create a profile based on Default"})).toHaveFocus();
 expect(checkbox).toBeEnabled();expect(within(dialog).getByRole("button",{name:"Save changes"})).toBeEnabled();

 fireEvent.click(checkbox);
 fireEvent.click(within(dialog).getByRole("button",{name:"Create a profile based on Default"}));
 expect(within(dialog).getByText("Discard your profile changes?")).toBeInTheDocument();
 fireEvent.click(within(dialog).getByRole("button",{name:"Discard changes"}));
 const create=await screen.findByRole("dialog",{name:"Create profile"});
 const name=within(create).getByRole("textbox",{name:"Profile name"});
 expect(name).toHaveValue("");await waitFor(()=>expect(name).toHaveFocus());
 expect(within(create).getByText("Based on Default. Add or remove components to make it yours.")).toBeInTheDocument();
 expect(within(create).getByRole("button",{name:/^Version for Codex: /})).toBeEnabled();
 expect(within(create).getByRole("button",{name:/^Version for GitLab CLI: /})).toBeEnabled();
 expect(within(create).getByRole("checkbox",{name:"Private API"})).not.toBeChecked();
});

it("lists Default first with the System mark, then the user's profiles by name",async()=>{
 const named=(id:string,name:string)=>({...profile,id,name});
 vi.mocked(api.environmentProfiles).mockResolvedValue({profiles:[named("z","Zeta"),named("b","beta"),defaultProfile,named("a","Alpha")],server_time:new Date().toISOString()});
 render(<MantineProvider><ProfilesPanel /></MantineProvider>);
 await screen.findByRole("article",{name:"Zeta"});
 const rows=screen.getAllByRole("article");
 expect(rows.map(row=>row.getAttribute("aria-label"))).toEqual(["Default","Alpha","beta","Zeta"]);
 expect(within(rows[0]).getByText("System")).toBeInTheDocument();
 for (const row of rows.slice(1)) expect(within(row).queryByText("System")).not.toBeInTheDocument();
});

it("shows Default's live components while an upgrade is pending, and Create based on Default copies exactly those",async()=>{
 const pending:EnvironmentProfile={...defaultProfile,candidate:{state:"failed",reason:"verification failed",
  definition:{...defaultProfile.definition,tools:[...defaultProfile.definition.tools,{id:"github-cli",selector:{kind:"latest"}}]}}};
 vi.mocked(api.environmentProfiles).mockResolvedValue({profiles:[pending,profile],server_time:new Date().toISOString()});
 render(<MantineProvider><ProfilesPanel /></MantineProvider>);
 await edit("Default");
 const dialog=screen.getByRole("dialog",{name:"Default"});
 const listed=within(within(dialog).getByRole("list",{name:"Default components"})).getAllByRole("listitem").map(item=>item.querySelector(".profile-component-name")?.textContent);
 expect(listed).toEqual(["Codex","GitLab CLI"]);
 expect(within(dialog).getByText("Change was not applied: verification failed")).toBeInTheDocument();
 fireEvent.click(within(dialog).getByRole("button",{name:"Create a profile based on Default"}));
 const create=await screen.findByRole("dialog",{name:"Create profile"});
 const drafted=within(create).getAllByRole("button",{name:/^Remove /}).map(button=>button.getAttribute("aria-label")!.slice("Remove ".length));
 expect(drafted).toEqual(listed);
});
