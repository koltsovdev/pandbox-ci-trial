// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { api, type ComponentVersions } from "../../api";
import { catalogNotice, observeComponentCatalog } from "./componentCatalog";
import { catalogFixture } from "./catalogFixture.test-utils";

afterEach(() => { vi.restoreAllMocks(); vi.useRealTimers(); });
const pending = (phase: "idle" | "queued" | "running" = "running"):ComponentVersions => catalogFixture({
  fresh:false,complete:false,latest_version:null,versions:[],refresh:{phase,generation:4,attempts:1},retry_after_ms:500,
});

it("uses the saved catalog count for empty failures and filtered results",()=>{
 const message="Python versions are unavailable because the catalog worker is missing a required dependency.";
 const empty=catalogFixture({saved_release_count:0,refresh:{phase:"failed",generation:8,attempts:1,failure:{code:"executor_dependency_missing",message}}});
 expect(catalogNotice(empty)).toBe(message);
 expect(catalogNotice(empty)).not.toContain("saved versions remain available");
 const populated=catalogFixture({saved_release_count:4,versions:[{version:"3.13.0"}],refresh:{phase:"failed",generation:8,attempts:1,failure:{code:"upstream_unavailable",message:"The version provider is temporarily unavailable. Previously saved versions remain available."}}});
 expect(catalogNotice(populated)).toContain("Previously saved versions remain available.");
 const filtered=catalogFixture({complete:true,saved_release_count:4,total_count:0,versions:[],refresh:{phase:"failed",generation:8,attempts:1,failure:{code:"upstream_unavailable",message:"The version provider is temporarily unavailable. Previously saved versions remain available."}}});
 expect(catalogNotice(filtered,"3.12")).toContain("No saved versions match this search.");
 expect(catalogNotice(filtered,"3.12")).toContain("Previously saved versions remain available.");
});

it("does not use the filtered page to claim saved versions during refresh",()=>{
 const filtered=catalogFixture({saved_release_count:5,versions:[],refresh:{phase:"running",generation:2,attempts:1}});
 expect(catalogNotice(filtered,"3.12")).toContain("No matching versions appear in this page.");
 expect(catalogNotice(filtered,"3.12")).toContain("Saved versions are available while the catalog refreshes.");
});

// Docker Hub lists a limited history without sign-in: the server reports it as
// incomplete, with no total, so a missing match is never final.
it("keeps a history-limited catalog incomplete, with and without a search",()=>{
 const limited=catalogFixture({fresh:true,complete:false,saved_release_count:1000,latest_version:"19.0",versions:[{version:"19.0"},{version:"18.1"}]});
 const filtered={...limited,versions:[]};
 for(const [result,query] of [[limited,""],[filtered,"13.4"]] as const){
  expect(catalogNotice(result,query)).toBe("This version history is incomplete; a missing match does not confirm that the version is unavailable.");
  expect(catalogNotice(result,query)).not.toContain("No saved versions match");
 }
});

it("one ensure observes durable work instead of restarting discovery",async()=>{
 vi.useFakeTimers({toFake:["setTimeout","clearTimeout","performance"]});
 const get=vi.spyOn(api,"componentVersions").mockResolvedValueOnce(pending("idle")).mockResolvedValueOnce(pending()).mockResolvedValue(catalogFixture({fresh:true,complete:true,latest_version:"8.0.4"}));
 const post=vi.spyOn(api,"refreshComponentVersions").mockResolvedValue(pending("queued"));
 const observed:ComponentVersions[]=[];
 const task=observeComponentCatalog("services","mongo","",new AbortController().signal,result=>observed.push(result));
 await vi.runAllTimersAsync();await task;
 expect(post).toHaveBeenCalledTimes(1);expect(post.mock.calls[0][2]).toEqual({action:"ensure"});expect(get).toHaveBeenCalledTimes(3);
 expect(observed.at(-1)?.fresh).toBe(true);
});

it("a lost POST response joins the same identity with GET and never sends a second POST",async()=>{
 vi.useFakeTimers({toFake:["setTimeout","clearTimeout","performance"]});
 const get=vi.spyOn(api,"componentVersions").mockResolvedValueOnce(pending("idle")).mockResolvedValueOnce(pending()).mockResolvedValueOnce(pending()).mockResolvedValue(catalogFixture({fresh:true,complete:true,latest_version:"8.0.4"}));
 const post=vi.spyOn(api,"refreshComponentVersions").mockRejectedValue(new TypeError("response lost"));
 const task=observeComponentCatalog("tools","go","",new AbortController().signal,()=>{});
 await vi.runAllTimersAsync();await task;
 expect(post).toHaveBeenCalledTimes(1);expect(get).toHaveBeenCalledTimes(4);
});

it("storage failure is not absence and cannot enqueue a refresh",async()=>{
 vi.spyOn(api,"componentVersions").mockRejectedValue(new Error("Mongo unavailable"));
 const post=vi.spyOn(api,"refreshComponentVersions");
 await expect(observeComponentCatalog("services","mongo","",new AbortController().signal,()=>{})).rejects.toThrow("Mongo unavailable");
 expect(post).not.toHaveBeenCalled();
});

it("pending observation ends within 30s and closing cancels reads without cancelling worker work",async()=>{
 vi.useFakeTimers({toFake:["setTimeout","clearTimeout","performance"]});
 const get=vi.spyOn(api,"componentVersions").mockResolvedValue(pending());
 const post=vi.spyOn(api,"refreshComponentVersions");
 const task=observeComponentCatalog("services","mongo","",new AbortController().signal,()=>{});
 await vi.runAllTimersAsync();await task;
 expect(performance.now()).toBeLessThanOrEqual(30_000);expect(get.mock.calls.length).toBeLessThanOrEqual(61);expect(post).not.toHaveBeenCalled();
 const parent=new AbortController();const closed=observeComponentCatalog("services","mongo","",parent.signal,()=>{});
 await Promise.resolve();parent.abort();await vi.runAllTimersAsync();await closed;
 expect(post).not.toHaveBeenCalled();
});

it('ensures general discovery when a different Exact owner finishes during polling', async () => {
 vi.useFakeTimers();
 const get=vi.spyOn(api,'componentVersions')
  .mockResolvedValueOnce(pending('running'))
  .mockResolvedValueOnce({...pending('idle'),refresh:{phase:'idle',generation:4,attempts:1}})
  .mockResolvedValueOnce({...pending('queued'),refresh:{phase:'queued',generation:5,attempts:0}})
  .mockResolvedValue(catalogFixture({fresh:true,complete:true,latest_version:'8.0.4',versions:[{version:'8.0.4'}],refresh:{phase:'idle',generation:5,attempts:1}}));
 const command=vi.spyOn(api,'refreshComponentVersions').mockResolvedValue(pending('queued'));
 const publish=vi.fn();
 const controller=new AbortController();
 const observation=observeComponentCatalog('services','mongo','',controller.signal,publish);
 await vi.advanceTimersByTimeAsync(0);
 expect(command).not.toHaveBeenCalled();
 await vi.advanceTimersByTimeAsync(1000);
 await observation;
 expect(command).toHaveBeenCalledTimes(1);
 expect(command.mock.calls[0][2]).toEqual({action:'ensure'});
 expect(get).toHaveBeenCalledTimes(4);
 expect(publish).toHaveBeenLastCalledWith(expect.objectContaining({fresh:true,latest_version:'8.0.4'}));
});
