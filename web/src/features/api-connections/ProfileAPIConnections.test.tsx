// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { useState } from "react";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { api, type APIConnection } from "../../api";
import { setAccessPhase } from "../auth/authContext";
import { ProfileAPIConnections } from "./ProfileAPIConnections";
import { useAPIConnectionList } from "./useAPIConnectionList";

const connection: APIConnection = { id: "api-" + "1".repeat(32), name: "Private API", base_url: "https://api.example/", documentation: "API docs", token_configured: true, revision: 1, created_at: "2026-10-30T00:00:00Z", updated_at: "2026-10-30T00:00:00Z" };
function Assignments() {
 const list = useAPIConnectionList();
 const [selected,setSelected] = useState([connection.id]);
 return <ProfileAPIConnections name="Default" selected={selected} onChange={setSelected} list={list} disabled={false} />;
}
function deferredList() {
 let resolve!: (value: { api_connections: APIConnection[] }) => void;
 let reject!: (reason: unknown) => void;
 const promise = new Promise<{ api_connections: APIConnection[] }>((yes,no)=>{resolve=yes;reject=no});
 return {promise,resolve,reject};
}
beforeEach(()=>setAccessPhase("ready"));
afterEach(()=>{cleanup();vi.restoreAllMocks()});
it("keeps unknown assigned IDs neutral until a successful list read",async()=>{
 const pending=deferredList();vi.spyOn(api,"apiConnections").mockReturnValue(pending.promise);render(<Assignments />);
 expect(screen.getByText("Loading API connections…")).toBeVisible();expect(screen.getByText(`Assigned connection (${connection.id})`)).toBeVisible();expect(screen.queryByText(/Deleted connection/)).not.toBeInTheDocument();
 await act(async()=>pending.resolve({api_connections:[connection]}));expect(await screen.findByRole("checkbox",{name:"Private API"})).toBeChecked();
 fireEvent.click(screen.getByRole("checkbox",{name:"Private API"}));expect(screen.getByRole("checkbox",{name:"Private API"})).not.toBeChecked();expect(screen.queryByRole("button",{name:"Save API connections"})).not.toBeInTheDocument();
});
it("retries a failed list and removes deleted IDs when selection changes",async()=>{
 vi.spyOn(api,"apiConnections").mockRejectedValueOnce(new Error("List unavailable")).mockResolvedValueOnce({api_connections:[{...connection,id:"api-"+"2".repeat(32),name:"Other API"}]});render(<Assignments />);
 expect(await screen.findByRole("alert")).toHaveTextContent("List unavailable");fireEvent.click(screen.getByRole("button",{name:"Reload connections"}));
 expect(await screen.findByText(/Deleted connection \(removed when saved\)/)).toBeVisible();fireEvent.click(screen.getByRole("checkbox",{name:"Other API"}));expect(screen.queryByText(/Deleted connection/)).not.toBeInTheDocument();
});
it.each(["aborted failure","stale success"])("ignores %s after access resumes",async outcome=>{
 const pending=deferredList();const list=vi.spyOn(api,"apiConnections").mockReturnValueOnce(pending.promise).mockResolvedValueOnce({api_connections:[connection]});render(<Assignments />);
 const signal=list.mock.calls[0][0];act(()=>setAccessPhase("verifying"));expect(signal?.aborted).toBe(true);act(()=>setAccessPhase("ready"));expect(await screen.findByRole("checkbox",{name:"Private API"})).toBeChecked();
 await act(async()=>{if(outcome==="aborted failure")pending.reject(new DOMException("aborted","AbortError"));else pending.resolve({api_connections:[]})});
 expect(screen.queryByRole("alert")).not.toBeInTheDocument();expect(screen.queryByText(/Deleted connection/)).not.toBeInTheDocument();expect(screen.getByRole("checkbox",{name:"Private API"})).toBeChecked();
});

it("points an empty connection list to the Integrations panel", async () => {
 vi.spyOn(api, "apiConnections").mockResolvedValue({ api_connections: [] });
 render(<Assignments />);
 expect(await screen.findByText("Add connections in Settings → Integrations → API connections.")).toBeVisible();
});
