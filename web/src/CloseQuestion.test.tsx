// @vitest-environment jsdom
import { act, renderHook, waitFor } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { api, APIError, type TabCloseOperation } from './api';
import { useCloseQuestion } from './useTabClose';

afterEach(() => vi.restoreAllMocks());

const first:TabCloseOperation={operation_id:'first',session_id:'one',state:'question'};
const second:TabCloseOperation={operation_id:'second',session_id:'two',state:'question'};

it.each(['success','conflict','network'])('a late %s answer cannot clear another sandbox question',async(outcome)=>{
 let resolve!: (value:{close:TabCloseOperation})=>void;
 let reject!: (reason:unknown)=>void;
 const response=new Promise<{close:TabCloseOperation}>((yes,no)=>{resolve=yes;reject=no});
 vi.spyOn(api,'answerTabClose').mockReturnValue(response);
 const onConflict=vi.fn(),onError=vi.fn();
 const {result}=renderHook(()=>useCloseQuestion(onConflict,onError));
 act(()=>result.current.showQuestion(first));
 let pending!:Promise<void>;
 act(()=>{pending=result.current.answer('delete')});
 act(()=>result.current.showQuestion(second));
 await act(async()=>{
  if(outcome==='success')resolve({close:{...first,state:'deleting'}});
  else reject(outcome==='conflict'?new APIError({status:409,code:'close_conflict',body:{},message:'Changed'}):new Error('Network offline'));
  await pending;
 });
 await waitFor(()=>expect(result.current.question?.operation_id).toBe('second'));
 expect(onConflict).not.toHaveBeenCalled();
 expect(onError).toHaveBeenCalledTimes(outcome==='network'?1:0);
 if(outcome==='network')expect(onError).toHaveBeenCalledWith(expect.objectContaining({message:'Network offline'}));
});
