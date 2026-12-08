// @vitest-environment jsdom
import { act, cleanup, renderHook, waitFor } from '@testing-library/react';
import { useState } from 'react';
import { afterEach, expect, it, vi } from 'vitest';
import { api, type EnvironmentProfile } from '../../api';
import { useEnvironmentProfiles } from './useEnvironmentProfiles';

const profile = (id: string): EnvironmentProfile => ({ id, name: id, revision: 1, status: 'preparing', definition: { tools: [], services: [] } });
const first = profile('first'), other = profile('other'), fallback = profile('default');
const page = (profiles: EnvironmentProfile[]) => ({ profiles, server_time: new Date().toISOString() });
afterEach(() => { cleanup(); vi.restoreAllMocks(); });

it.each(['selection', 'save'] as const)('preserves a newer %s when an older unknown archive is reconciled', async mode => {
  let poll!: () => void;
  const realInterval = window.setTimeout.bind(window);
  vi.spyOn(window, 'setTimeout').mockImplementation(((callback: () => void, delay?: number) => {
    if (delay === 2500) { poll = callback; return 12345; }
    return realInterval(callback, delay);
  }) as typeof window.setTimeout);
  vi.spyOn(api, 'environmentProfiles').mockResolvedValue(page([fallback, first, other]));
  vi.spyOn(api, 'archiveEnvironmentProfile').mockRejectedValue(new TypeError('lost acknowledgement'));
  vi.spyOn(api, 'createEnvironmentProfile').mockResolvedValue({ profile: other });
  const { result } = renderHook(() => {
    const [id, choose] = useState(first.id);
    return { ...useEnvironmentProfiles(true, id, selected => choose(selected?.id ?? '')), choose, id };
  });
  await waitFor(() => expect(result.current.profiles).toHaveLength(3));
  vi.mocked(api.environmentProfiles).mockRejectedValueOnce(new Error('read-back unavailable'));
  await act(async () => { await result.current.archive(first).catch(() => {}); });
  await act(async () => {
    if (mode === 'save') await result.current.save(null, other.name, other.definition);
    else result.current.choose(other.id);
  });
  expect(result.current.id).toBe(other.id);
  vi.mocked(api.environmentProfiles).mockResolvedValue(page([fallback, other]));
  await act(async () => { poll(); });
  expect(result.current.profiles.map(p => p.id)).toEqual(['default', 'other']);
  expect(result.current.id).toBe(other.id);
  expect(api.archiveEnvironmentProfile).toHaveBeenCalledTimes(1);
});
