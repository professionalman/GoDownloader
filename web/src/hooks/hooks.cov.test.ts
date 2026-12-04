import { describe, it, expect, vi, beforeEach } from 'vitest';
import { act, renderHook, waitFor } from '@testing-library/react';
import {
  useJobCapabilities,
  clearJobCapabilitiesCache,
  invalidateJobCapabilities,
} from './useJobCapabilities';
import { useJobSelection } from './useJobSelection';
import * as api from '../api';
import type { Job, JobCapabilities } from '../types';

vi.mock('../api', () => ({
  getJobCapabilities: vi.fn(),
}));

const mocked = vi.mocked(api.getJobCapabilities);

function caps(tag: string): JobCapabilities {
  return { pause: { supported: true, mutableNow: tag === 'live' } } as unknown as JobCapabilities;
}

function job(id: string, status = 'downloading', updatedAt = 't0'): Job {
  return { id, status, updatedAt } as unknown as Job;
}

function deferred<T>() {
  let resolve!: (v: T) => void;
  let reject!: (e: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

describe('useJobCapabilities (additional behaviour)', () => {
  beforeEach(() => {
    mocked.mockReset();
    clearJobCapabilitiesCache();
  });

  it('accepts a bare job id string and caches under it', async () => {
    mocked.mockResolvedValue(caps('a'));
    const { result } = renderHook(() => useJobCapabilities('job-s'));
    expect(result.current.loading).toBe(true);
    await waitFor(() => expect(result.current.loading).toBe(false));
    expect(result.current.capabilities).toEqual(caps('a'));
    expect(mocked).toHaveBeenCalledWith('job-s');

    // A second consumer is served from the cache synchronously.
    const second = renderHook(() => useJobCapabilities('job-s'));
    expect(second.result.current.loading).toBe(false);
    expect(second.result.current.capabilities).toEqual(caps('a'));
    expect(mocked).toHaveBeenCalledTimes(1);
  });

  it('yields null capabilities when the fetch fails', async () => {
    mocked.mockRejectedValue(new Error('boom'));
    const { result } = renderHook(() => useJobCapabilities(job('j-err')));
    await waitFor(() => expect(result.current.loading).toBe(false));
    expect(result.current.capabilities).toBeNull();
  });

  it('ignores a stale result after the job changes', async () => {
    const first = deferred<JobCapabilities>();
    mocked.mockReturnValueOnce(first.promise).mockResolvedValueOnce(caps('second'));
    const { result, rerender } = renderHook(({ j }) => useJobCapabilities(j), {
      initialProps: { j: job('a') as Job | null },
    });
    rerender({ j: job('b') });
    await waitFor(() => expect(result.current.capabilities).toEqual(caps('second')));
    await act(async () => {
      first.resolve(caps('stale'));
      await first.promise;
    });
    expect(result.current.capabilities).toEqual(caps('second'));
    expect(result.current.loading).toBe(false);
  });

  it('ignores a stale failure after the job is cleared', async () => {
    const first = deferred<JobCapabilities>();
    mocked.mockReturnValueOnce(first.promise);
    const { result, rerender } = renderHook(({ j }) => useJobCapabilities(j), {
      initialProps: { j: job('a') as Job | null },
    });
    rerender({ j: null });
    expect(result.current.capabilities).toBeNull();
    expect(result.current.loading).toBe(false);
    await act(async () => {
      first.reject(new Error('late'));
      await first.promise.catch(() => undefined);
    });
    expect(result.current.capabilities).toBeNull();
    expect(result.current.loading).toBe(false);
  });

  it('refetch bypasses the cache and stores the fresh result', async () => {
    mocked.mockResolvedValueOnce(caps('old')).mockResolvedValueOnce(caps('live'));
    const { result } = renderHook(() => useJobCapabilities(job('r')));
    await waitFor(() => expect(result.current.capabilities).toEqual(caps('old')));

    act(() => result.current.refetch());
    expect(result.current.loading).toBe(true);
    await waitFor(() => expect(result.current.loading).toBe(false));
    expect(result.current.capabilities).toEqual(caps('live'));
    expect(mocked).toHaveBeenCalledTimes(2);

    // The refetched value is now what a new consumer gets from the cache.
    const again = renderHook(() => useJobCapabilities(job('r')));
    expect(again.result.current.capabilities).toEqual(caps('live'));
  });

  it('refetch failure clears capabilities, and refetch without a job is a no-op', async () => {
    mocked.mockResolvedValueOnce(caps('x')).mockRejectedValueOnce(new Error('gone'));
    const { result } = renderHook(() => useJobCapabilities(job('f')));
    await waitFor(() => expect(result.current.capabilities).toEqual(caps('x')));
    act(() => result.current.refetch());
    await waitFor(() => expect(result.current.loading).toBe(false));
    expect(result.current.capabilities).toBeNull();

    const none = renderHook(() => useJobCapabilities(undefined));
    act(() => none.result.current.refetch());
    expect(none.result.current.loading).toBe(false);
    expect(mocked).toHaveBeenCalledTimes(2);
  });

  it('clearing by job id removes only that job, invalidate-all clears everything', async () => {
    mocked.mockImplementation(async (id: string) => caps(id));
    const a = renderHook(() => useJobCapabilities(job('a', 'paused')));
    const b = renderHook(() => useJobCapabilities(job('ab', 'paused')));
    await waitFor(() => expect(a.result.current.loading).toBe(false));
    await waitFor(() => expect(b.result.current.loading).toBe(false));
    expect(mocked).toHaveBeenCalledTimes(2);

    invalidateJobCapabilities('a');
    // 'ab' must survive a clear of 'a' (prefix match is on "a:" only).
    renderHook(() => useJobCapabilities(job('ab', 'paused')));
    expect(mocked).toHaveBeenCalledTimes(2);
    const a2 = renderHook(() => useJobCapabilities(job('a', 'paused')));
    await waitFor(() => expect(a2.result.current.loading).toBe(false));
    expect(mocked).toHaveBeenCalledTimes(3);

    invalidateJobCapabilities();
    const b2 = renderHook(() => useJobCapabilities(job('ab', 'paused')));
    await waitFor(() => expect(b2.result.current.loading).toBe(false));
    expect(mocked).toHaveBeenCalledTimes(4);
  });
});

describe('useJobSelection.clearSelection', () => {
  it('empties the selection', () => {
    const jobs = [job('1'), job('2')];
    const { result } = renderHook(() => useJobSelection(jobs));
    act(() => result.current.selectVisible(['1', '2']));
    expect([...result.current.selectedIds].sort()).toEqual(['1', '2']);
    act(() => result.current.clearSelection());
    expect(result.current.selectedIds.size).toBe(0);
  });
});
