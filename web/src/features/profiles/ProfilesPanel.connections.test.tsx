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
 await waitFor(()=>expect(assign).toHaveBeenCalledWith("custom",2,[connection.id]));expect(await screen.findByRole("button",{name:"Reload current profile"})).toBeVisible();expect(screen.getByRole("checkbox",{name:"Private API"})).toBeChecked();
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
