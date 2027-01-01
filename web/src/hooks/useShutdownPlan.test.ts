import { act, renderHook } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import * as api from '../api';
import { useShutdownPlan } from './useShutdownPlan';

vi.mock('../api', () => ({
  getShutdownPlan: vi.fn(),
  setShutdownPlan: vi.fn(),
  onShutdownPlanChanged: vi.fn(),
}));
const m = vi.mocked(api);

const plan = (secondsLeft: number, enabled = true): api.ShutdownPlan => ({ enabled, secondsLeft });
const wait = (ms = 0) => act(async () => void (await vi.advanceTimersByTimeAsync(ms)));
const stop = vi.fn();
let report!: () => void;

beforeEach(() => {
  vi.useFakeTimers();
  vi.resetAllMocks();
  m.getShutdownPlan.mockResolvedValue(plan(0, false));
  m.onShutdownPlanChanged.mockImplementation((listener) => {
    report = listener;
    return stop;
  });
});
afterEach(() => vi.useRealTimers());

it('drops an answer that is older than the last change', async () => {
  let answer!: (plan: api.ShutdownPlan) => void;
  const { result } = renderHook(() => useShutdownPlan(() => {}));
  await wait();
  m.getShutdownPlan.mockReturnValueOnce(new Promise((resolve) => { answer = resolve; }));
  report();
  m.setShutdownPlan.mockResolvedValue(plan(0, false));
  await act(() => result.current.planShutdown(false));
  await act(async () => answer(plan(30)));
  expect(result.current.shutdownPlan).toEqual(plan(0, false));
});

it('reads the plan again after a read that failed', async () => {
  m.getShutdownPlan.mockRejectedValueOnce(new Error('busy'));
  const { result } = renderHook(() => useShutdownPlan(() => {}));
  await wait();
  expect(result.current.shutdownPlan).toBeNull();

  m.getShutdownPlan.mockResolvedValueOnce(plan(10)).mockRejectedValueOnce(new Error('busy')).mockResolvedValue(plan(8));
  report();
  await wait();
  await wait(1_000);
  expect(result.current.shutdownPlan).toEqual(plan(10));
  await wait(1_000);
  expect(result.current.shutdownPlan).toEqual(plan(8));
});

it('leaves the plan as it is when a change fails, and passes the reason on', async () => {
  m.getShutdownPlan.mockResolvedValue(plan(20));
  const { result } = renderHook(() => useShutdownPlan(() => {}));
  await wait();
  m.setShutdownPlan.mockRejectedValue(new Error('not now'));
  await act(() => expect(result.current.planShutdown(false)).rejects.toThrow('not now'));
  expect(result.current.shutdownPlan).toEqual(plan(20));
});

it('stops listening and counting with the window', async () => {
  m.getShutdownPlan.mockResolvedValue(plan(20));
  const { unmount } = renderHook(() => useShutdownPlan(() => {}));
  await wait();
  unmount();
  m.getShutdownPlan.mockClear();
  await wait(3_000);
  expect(stop).toHaveBeenCalledTimes(1);
  expect(m.getShutdownPlan).not.toHaveBeenCalled();
});
