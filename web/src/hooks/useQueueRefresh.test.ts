import { act, renderHook } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { getQueueSnapshot } from '../api';
import type { QueueSnapshot } from '../types';
import { useQueueRefresh } from './useQueueRefresh';

vi.mock('../api', () => ({ getQueueSnapshot: vi.fn() }));
const load = vi.mocked(getQueueSnapshot);

function queue(queuedDownloads: number): QueueSnapshot {
  return { maxConcurrentDownloads: 3, runningDownloads: 0, queuedDownloads, pausedDownloads: 0, items: [] };
}

const wait = (ms: number) => act(async () => void (await vi.advanceTimersByTimeAsync(ms)));

beforeEach(() => {
  vi.useFakeTimers();
  load.mockReset();
  load.mockResolvedValue(queue(0));
});
afterEach(() => vi.useRealTimers());

describe('useQueueRefresh', () => {
  it('turns many changes within 250 ms into one reload', async () => {
    const { result } = renderHook(() => useQueueRefresh());
    for (let i = 0; i < 40; i++) {
      result.current.refreshQueue();
      await wait(5);
    }
    await wait(250);
    expect(load).toHaveBeenCalledTimes(1);
  });

  it('reloads at once after an action of the user, and only once', async () => {
    const { result } = renderHook(() => useQueueRefresh());
    result.current.refreshQueue();
    result.current.reloadQueue();
    expect(load).toHaveBeenCalledTimes(1);
    await wait(250);
    expect(load).toHaveBeenCalledTimes(1);
  });

  it('ignores an answer that arrives after a newer one', async () => {
    const answers: ((snapshot: QueueSnapshot) => void)[] = [];
    load.mockImplementation(() => new Promise((resolve) => answers.push(resolve)));
    const { result } = renderHook(() => useQueueRefresh());
    result.current.refreshQueue();
    await wait(250);
    result.current.refreshQueue();
    await wait(250);
    await act(async () => answers[1](queue(2)));
    await act(async () => answers[0](queue(9)));
    expect(result.current.queueSnapshot?.queuedDownloads).toBe(2);
  });

  it('ignores an answer that is older than a queue that came with the whole list', async () => {
    let answer!: (snapshot: QueueSnapshot) => void;
    load.mockImplementation(() => new Promise((resolve) => { answer = resolve; }));
    const { result } = renderHook(() => useQueueRefresh());
    result.current.refreshQueue();
    await wait(250);
    act(() => result.current.setQueueSnapshot(queue(1)));
    await act(async () => answer(queue(9)));
    expect(result.current.queueSnapshot?.queuedDownloads).toBe(1);
  });

  it('reloads every 15 seconds only while something waits', async () => {
    load.mockResolvedValue(queue(1));
    const { result, unmount } = renderHook(() => useQueueRefresh());
    await wait(60_000);
    expect(load).not.toHaveBeenCalled();

    act(() => result.current.setQueueSnapshot(queue(1)));
    await wait(15_250);
    expect(load).toHaveBeenCalledTimes(1);
    load.mockResolvedValue(queue(0));
    await wait(15_000);
    expect(load).toHaveBeenCalledTimes(2);
    await wait(60_000);
    expect(load).toHaveBeenCalledTimes(2);

    act(() => result.current.setQueueSnapshot(queue(1)));
    unmount();
    await wait(60_000);
    expect(load).toHaveBeenCalledTimes(2);
  });
});
