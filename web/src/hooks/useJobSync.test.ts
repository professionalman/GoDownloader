import { act, renderHook } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { getJobs, getSyncSnapshot, subscribeEvents } from '../api';
import type { Job, SyncSnapshot } from '../types';
import { useJobSync } from './useJobSync';

vi.mock('../api', () => ({ getJobs: vi.fn(), getSyncSnapshot: vi.fn(), subscribeEvents: vi.fn() }));
const loadSnapshot = vi.mocked(getSyncSnapshot);

type Options = Parameters<typeof subscribeEvents>[0];
let streams: { options: Options; close: ReturnType<typeof vi.fn> }[];
let onSubscribe: (options: Options) => void;
const refreshQueue = vi.fn();
const setQueueSnapshot = vi.fn();

function job(id: string, change: Partial<Job> = {}): Job {
  const time = '2026-08-04T10:00:00Z';
  return { id, name: id, status: 'downloading', priority: 'normal', createdAt: time, updatedAt: time, ...change } as Job;
}

function snapshot(cursor: number, jobs: Job[] = []): SyncSnapshot {
  return { cursor, jobs, queue: { queuedDownloads: 0 } } as unknown as SyncSnapshot;
}

const wait = (ms: number) => act(async () => void (await vi.advanceTimersByTimeAsync(ms)));
const newest = () => streams[streams.length - 1].options;

async function start() {
  const view = renderHook(() => useJobSync({ refreshQueue, setQueueSnapshot }));
  await wait(0);
  return view;
}

/** The pauses, in milliseconds, between the attempts to load the list during the given time. */
async function pausesBetweenLoads(duration: number): Promise<number[]> {
  const times: number[] = [];
  const answer = loadSnapshot.getMockImplementation()!;
  loadSnapshot.mockImplementation(() => {
    times.push(Date.now());
    return answer();
  });
  const begin = Date.now();
  // In small steps, so that React can connect again between two attempts.
  while (Date.now() < begin + duration) await wait(100);
  return times.map((time, i) => time - (i === 0 ? begin : times[i - 1]));
}

beforeEach(() => {
  vi.useFakeTimers();
  vi.clearAllMocks();
  vi.spyOn(console, 'error').mockImplementation(() => {});
  streams = [];
  onSubscribe = () => {};
  vi.mocked(subscribeEvents).mockImplementation((options) => {
    const stream = { options, close: vi.fn() };
    streams.push(stream);
    onSubscribe(options);
    return stream;
  });
  vi.mocked(getJobs).mockResolvedValue([]);
  loadSnapshot.mockImplementation(async () => snapshot(5, [job('a'), job('b')]));
});
afterEach(() => vi.useRealTimers());

describe('useJobSync: when the queue is loaded again', () => {
  it('does so when a download appears, disappears or changes status or priority, but not for progress', async () => {
    const { result } = await start();
    act(() => newest().onEvent('job.updated', job('a', { completedBytes: 10, speedBytesPerSecond: 5 })));
    act(() => newest().onEvent('job.updated', job('a', { completedBytes: 20 }), 6));
    expect(result.current.jobs[0].completedBytes).toBe(20);
    expect(refreshQueue).not.toHaveBeenCalled();

    act(() => newest().onEvent('job.updated', job('a', { status: 'paused' }), 7));
    expect(refreshQueue).toHaveBeenCalledTimes(1);
    act(() => newest().onEvent('job.updated', job('a', { status: 'paused', priority: 'high' }), 8));
    expect(refreshQueue).toHaveBeenCalledTimes(2);
    act(() => newest().onEvent('job.created', job('c'), 9));
    expect(refreshQueue).toHaveBeenCalledTimes(3);
    act(() => newest().onEvent('job.deleted', job('c'), 10));
    expect(refreshQueue).toHaveBeenCalledTimes(4);
    act(() => newest().onEvent('job.deleted', job('c'), 11));
    expect(refreshQueue).toHaveBeenCalledTimes(4);
  });

  it('does not add an entry for an event without a download', async () => {
    const { result } = await start();
    act(() => newest().onEvent('diagnostic.ping', {} as Job));
    expect(result.current.jobs.map((entry) => entry.id)).toEqual(['a', 'b']);
  });

  it('puts a new download on top', async () => {
    const { result } = await start();
    act(() => newest().onEvent('job.created', job('c', { createdAt: '2026-08-04T11:00:00Z' }), 6));
    act(() => newest().onEvent('job.created', job('old', { createdAt: '2026-08-01T11:00:00Z' }), 7));
    expect(result.current.jobs.map((entry) => entry.id)).toEqual(['c', 'a', 'b', 'old']);
  });
});

describe('useJobSync: trying again', () => {
  it('tries after 1, 2, 5, 10 and then every 30 seconds while the list cannot be loaded', async () => {
    loadSnapshot.mockImplementation(async () => Promise.reject(new Error('down')));
    const { result } = await start();
    expect(result.current.loadFailed).toBe(true);
    expect(result.current.initialLoading).toBe(false);
    expect(await pausesBetweenLoads(80_000)).toEqual([1_000, 2_000, 5_000, 10_000, 30_000, 30_000]);
    expect(result.current.connectionState).toBe('reconnecting');

    loadSnapshot.mockImplementation(async () => snapshot(5, [job('a')]));
    await wait(30_000);
    expect(result.current.loadFailed).toBe(false);
    expect(result.current.jobs.map((entry) => entry.id)).toEqual(['a']);
    act(() => newest().onConnected!());
    expect(result.current.connectionState).toBe('connected');
  });

  it('uses the same pauses when the list loads but the missed events can never be read', async () => {
    onSubscribe = (options) => {
      if ((options.getCursor?.() ?? 0) > 0) setTimeout(() => options.onError!(new Error('events unavailable')), 0);
    };
    const { result } = await start();
    const pauses = await pausesBetweenLoads(80_000);
    expect(pauses.map((pause) => Math.round(pause / 1000))).toEqual([0, 1, 2, 5, 10, 30, 30]);
    expect(result.current.connectionState).toBe('reconnecting');
  });

  it('uses the same pauses when the updates start every time but break again shortly after', async () => {
    onSubscribe = (options) => {
      if ((options.getCursor?.() ?? 0) === 0) return;
      setTimeout(() => options.onConnected!(), 0);
      setTimeout(() => options.onError!(new Error('lost')), 100);
    };
    await start();
    const pauses = await pausesBetweenLoads(80_000);
    expect(pauses.map((pause) => Math.round(pause / 1000))).toEqual([0, 1, 2, 5, 10, 30, 30]);
  });

  it('starts again without a pause after the updates have worked for a while', async () => {
    const { result } = await start();
    act(() => newest().onError!(new Error('lost')));
    await wait(0);
    act(() => newest().onConnected!());
    await wait(5_000);
    expect(result.current.connectionState).toBe('connected');
    loadSnapshot.mockClear();
    act(() => newest().onError!(new Error('lost again')));
    expect(loadSnapshot).toHaveBeenCalledTimes(1);
  });

  it('stops trying when the page is closed', async () => {
    loadSnapshot.mockImplementation(async () => Promise.reject(new Error('down')));
    const { unmount } = await start();
    unmount();
    loadSnapshot.mockClear();
    await wait(60_000);
    expect(loadSnapshot).not.toHaveBeenCalled();
  });
});

describe('useJobSync: the first list', () => {
  it('keeps a download that arrived while the empty list was still loading', async () => {
    let answer!: (value: SyncSnapshot) => void;
    loadSnapshot.mockImplementation(() => new Promise((resolve) => { answer = resolve; }));
    const { result } = await start();
    act(() => newest().onEvent('job.created', job('early'), 1));
    await act(async () => answer(snapshot(0)));
    expect(result.current.jobs.map((entry) => entry.id)).toEqual(['early']);
    expect(streams).toHaveLength(1);
  });
});
