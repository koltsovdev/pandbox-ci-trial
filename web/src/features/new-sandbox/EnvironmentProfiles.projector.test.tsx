// @vitest-environment jsdom
import profilesData from "../../../../testdata/preparation-projector.json";
import type { EnvironmentProfile } from "../../api";
import {act, cleanup, renderHook, waitFor} from '@testing-library/react';
import {afterEach, expect, it, vi} from 'vitest';
import {api} from "../../api";
import {useEnvironmentProfiles} from "./useEnvironmentProfiles";
const profiles = profilesData as unknown as Record<string, EnvironmentProfile>;
afterEach(()=>{cleanup();vi.restoreAllMocks()});

it.each(['services','failed','ready'])('applies fresh production %s after observing publication',async (target)=>{
 let poll:()=>void=()=>{throw new Error('missing poll')};
 const realInterval=window.setTimeout.bind(window);
 vi.spyOn(window,'setTimeout').mockImplementation(((callback:any,delay?:number,...args:any[])=>{
   if(delay===2500){poll=callback;return 12345;}
   return realInterval(callback,delay,...args);
 }) as any);
 const list=vi.spyOn(api,'environmentProfiles').mockResolvedValue({profiles:[profiles.building],server_time:profiles.building.preparation!.observed_at});
 const {result}=renderHook(()=>useEnvironmentProfiles(true,'chat-wars',()=>{}));
 await waitFor(()=>expect(result.current.selected?.preparation?.stage).toBe('materializing'));
 list.mockResolvedValue({profiles:[profiles[target]],server_time:profiles[target].preparation!.observed_at});
 await act(async()=>{poll();await Promise.resolve()});
 expect(result.current.selected?.preparation?.stage).toBe(target==='ready'?'ready':'service_images');
 if(target==='ready')expect(result.current.selected?.status).toBe('ready');
 if(target==='failed') { expect(result.current.selected?.status).toBe('failed'); expect(result.current.selected?.preparation?.can_retry).toBe(true); }
});

it('rejects an older projector observation after crossing into Ready', async () => {
 let poll!: () => void;
 const realInterval = window.setTimeout.bind(window);
 vi.spyOn(window, 'setTimeout').mockImplementation(((callback:any, delay?:number, ...args:any[]) => {
   if (delay===2500) { poll=callback; return 12345; }
   return realInterval(callback,delay,...args);
 }) as typeof window.setTimeout);
 const list=vi.spyOn(api,'environmentProfiles').mockResolvedValue({profiles:[profiles.ready],server_time:profiles.ready.preparation!.observed_at});
 const {result}=renderHook(()=>useEnvironmentProfiles(true,'chat-wars',()=>{}));
 await waitFor(()=>expect(result.current.selected?.status).toBe('ready'));
 list.mockResolvedValue({profiles:[profiles.building],server_time:profiles.building.preparation!.observed_at});
 await act(async()=>{poll();await Promise.resolve()});
 expect(result.current.selected?.status).toBe('ready');
});
