// @vitest-environment jsdom
import {createElement} from 'react';
import {MantineProvider} from '@mantine/core';
import {act, cleanup, fireEvent, render, screen} from '@testing-library/react';
import {afterEach, expect, it, vi} from 'vitest';
import {api} from "../../api";
import {Input, TextArea} from "../../ui/Input";
import {Select} from "../../ui/Select";
import {ComponentPicker} from "./ComponentPicker";

afterEach(()=>{cleanup();vi.restoreAllMocks();vi.useRealTimers();vi.unstubAllGlobals();Reflect.deleteProperty(HTMLElement.prototype,'scrollIntoView')});

it('disables browser correction for component and version queries', () => {
 const props = {
  definition: {tools: [], services: []},
  onClose: () => {},
  onComponent: () => {},
  onVersion: () => {},
  onLatest: () => {},
 };
 const expectCorrectionDisabled = (name: string) => {
  const input = screen.getByRole('combobox', {name});
  expect(input.getAttribute('spellcheck')).toBe('false');
  expect(input.getAttribute('autocorrect')).toBe('off');
  expect(input.getAttribute('autocapitalize')).toBe('none');
 };
 const {rerender} = render(createElement(ComponentPicker, {...props, picker: {type: 'components'}}));
 expectCorrectionDisabled('Search components');
 rerender(createElement(ComponentPicker, {
  ...props,
  picker: {type: 'versions', kind: 'services', name: 'MongoDB', choice: {id: 'mongo', selector: {kind: 'latest'}}},
 }));
 expectCorrectionDisabled('Search versions for MongoDB');
});

it('keeps every Input and the select search as typed, with its autocomplete, and leaves ordinary text alone', () => {
 vi.stubGlobal('matchMedia', vi.fn().mockReturnValue({matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn()}));
 // jsdom has no scrollIntoView; the open select reveals its current option.
 Object.defineProperty(HTMLElement.prototype, 'scrollIntoView', {configurable: true, value: vi.fn()});
 render(createElement(MantineProvider, null,
  createElement(Input, {'aria-label': 'Branch'}),
  createElement(Input, {'aria-label': 'Bot token', type: 'password', autoComplete: 'new-password'}),
  createElement(TextArea, {'aria-label': 'Description'}),
  createElement(Select, {label: 'Time zone', searchLabel: 'Search time zones', value: 'UTC', display: 'UTC', onChange: () => {},
   getOptions: () => ({groups: [{options: [{value: 'UTC', title: 'UTC'}]}]})})));
 const token = screen.getByLabelText('Bot token');
 for (const field of [screen.getByLabelText('Branch'), token]) {
  expect([field.getAttribute('spellcheck'), field.getAttribute('autocorrect'), field.getAttribute('autocapitalize')]).toEqual(['false', 'off', 'none']);
 }
 expect(token.getAttribute('autocomplete')).toBe('new-password');
 const description = screen.getByLabelText('Description');
 expect([description.getAttribute('spellcheck'), description.getAttribute('autocorrect'), description.getAttribute('autocapitalize')]).toEqual([null, null, null]);
 fireEvent.click(screen.getByRole('button', {name: 'Time zone'}));
 const search = screen.getByRole('combobox', {name: 'Search time zones'});
 expect([search.getAttribute('spellcheck'), search.getAttribute('autocorrect'), search.getAttribute('autocapitalize')]).toEqual(['false', 'off', 'none']);
});

it('does not append a late history page from an earlier catalog revision',async()=>{
 vi.useFakeTimers({toFake:['setTimeout','clearTimeout','setInterval','clearInterval','performance']});
 let firstPages=0;
 let releasePage:(v:any)=>void=()=>{throw new Error('missing page request')};
 const snapshot=(revision:number,phase:string,versions:string[],next:number|null)=>({
  catalog_revision:revision,saved_release_count:versions.length,versions:versions.map(version=>({version})),next_page:next,
  latest_version:revision===2?'9.0.40':null,latest:null,fresh:revision===2,complete:revision===2,
  server_time:new Date().toISOString(),published_at:new Date().toISOString(),retry_after_ms:2000,
  refresh:{phase,generation:1,attempts:1},history_progress:{pages:revision,scanned:revision===2},
 });
 const old=snapshot(1,'running',Array.from({length:20},(_,i)=>`8.0.${40-i}`),2);
 const newer=snapshot(2,'idle',Array.from({length:20},(_,i)=>`9.0.${40-i}`),2);
 vi.spyOn(api,'componentVersions').mockImplementation(async(_kind,_id,_q,page)=>{
  if(page===2)return await new Promise(resolve=>{releasePage=resolve}) as any;
  return (firstPages++===0?old:newer) as any;
 });
 const choice={id:'mongo',key:'services:mongo',kind:'services',selector:{kind:'exact',version:'8.0.40'}};
 render(createElement(ComponentPicker,{picker:{type:'versions',kind:'services',choice} as any,
  definition:{tools:[],services:[]},onClose:()=>{},onComponent:()=>{},onVersion:()=>{},onLatest:()=>{}}));
 await act(async()=>{await vi.advanceTimersByTimeAsync(150)});
 expect(screen.getByRole('option',{name:'8.0.40'})).toBeTruthy();
 fireEvent.click(screen.getByRole('button',{name:'Show more'}));
 await act(async()=>{await vi.advanceTimersByTimeAsync(2000)});
 expect(screen.getByRole('option',{name:'9.0.40'})).toBeTruthy();
 await act(async()=>{releasePage(snapshot(1,'running',['8.0.20'],99));await Promise.resolve()});
 expect(screen.queryByRole('option',{name:'8.0.20'})).toBeNull();
 fireEvent.click(screen.getByRole('button',{name:'Show more'}));
 expect(vi.mocked(api.componentVersions).mock.calls.at(-1)?.[3]).toBe(2);
 expect(vi.mocked(api.componentVersions).mock.calls.at(-1)?.[5]).toBe(2);
});

it('removes expired Latest when polling keeps the same release revision', async () => {
 vi.useFakeTimers({toFake:['setTimeout','clearTimeout','setInterval','clearInterval','performance']});
 const snapshot=(fresh:boolean)=>({catalog_revision:1,saved_release_count:1,versions:[{version:'8.0.4'}],next_page:null,
  latest_version:'8.0.4',latest:null,fresh,complete:false,server_time:new Date().toISOString(),
  published_at:new Date().toISOString(),retry_after_ms:500,refresh:{phase:'running',generation:1,attempts:1}});
 vi.spyOn(api,'componentVersions').mockResolvedValueOnce(snapshot(true) as any).mockResolvedValue(snapshot(false) as any);
 const choice={id:'mongo',key:'services:mongo',kind:'services',selector:{kind:'exact',version:'8.0.4'}};
 render(createElement(ComponentPicker,{picker:{type:'versions',kind:'services',choice} as any,
   definition:{tools:[],services:[]},onClose:()=>{},onComponent:()=>{},onVersion:()=>{},onLatest:()=>{}}));
 await act(async()=>{await vi.advanceTimersByTimeAsync(150)});
 expect(screen.getByRole('option',{name:/Latest/})).toBeTruthy();
 await act(async()=>{await vi.advanceTimersByTimeAsync(500)});
 expect(screen.queryByRole('option',{name:/Latest/})).toBeNull();
 expect(screen.getByRole('option',{name:'8.0.4'})).toBeTruthy();
});

it('says in words why a catalog tool cannot be added and never shows the code', async () => {
 vi.useFakeTimers({toFake:['setTimeout','clearTimeout']});
 const row=(short:string,name:string,unavailable_reason?:string)=>({kind:'tools',short,name,description:'From the catalog',purpose:'Available in the terminal',symbol:'XX',unavailable_reason});
 vi.spyOn(api,'components').mockResolvedValue({components:[
  row('postgres','psql','backend_not_supported_on_this_platform'),
  row('redis','redis','backend_not_supported_on_this_platform'),
  row('mongodb','mongodb','backend_not_supported_on_this_platform'),
  row('ffmpeg','ffmpeg','backend_not_supported_on_this_platform'),
  row('later','later','a_future_reason'),
  row('psqldef','psqldef'),
 ],total_count:6,next_page:null} as any);
 const rows=(postgres:string)=>[
  ['psql',postgres],
  ['redis',"Not available: Pandbox cannot install redis yet. For a database, search for Redis and add the service."],
  ['mongodb',"Not available: Pandbox cannot install mongodb yet. For a database, search for MongoDB and add the service."],
  ['ffmpeg',"Not available: Pandbox cannot install this tool yet."],
  ['later',"Not available: Pandbox cannot install this component."],
 ];
 for (const [services,postgres] of [
  [[],"Not available: Pandbox cannot install psql yet. For a database, search for PostgreSQL and add the service."],
  [[{id:'postgres',selector:{kind:'latest'}}],"Not available: Pandbox cannot install psql yet. This profile already has the PostgreSQL service."],
 ] as const) {
  const onComponent=vi.fn();
  render(createElement(ComponentPicker,{picker:{type:'components'},definition:{tools:[],services:[...services]} as any,
   onClose:()=>{},onComponent,onVersion:()=>{},onLatest:()=>{}}));
  await act(async()=>{await vi.advanceTimersByTimeAsync(150)});
  for (const [name,text] of rows(postgres)) {
   const option=screen.getByRole('option',{name:`${name} — ${text}`}) as HTMLButtonElement;
   expect(option.textContent).toBe(`XX${name}${text}`);
   expect(option.disabled).toBe(true);
   fireEvent.click(option);
  }
  expect(onComponent).not.toHaveBeenCalled();
  const installable=screen.getByRole('option',{name:'psqldef — From the catalog'}) as HTMLButtonElement;
  expect(installable.disabled).toBe(false);
  fireEvent.click(installable);
  expect(onComponent).toHaveBeenCalledTimes(1);
  expect(document.body.innerHTML).not.toMatch(/backend_not_supported|a_future_reason|platform/);
  cleanup();
 }
});
