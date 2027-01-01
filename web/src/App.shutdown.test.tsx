import { act, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { Job } from './types';
import * as api from './api';
import App from './App';

vi.mock('./api', async (original) => ({
  ...(await original<typeof api>()),
  getSyncSnapshot: vi.fn(),
  getQueueSnapshot: vi.fn(),
  getSettings: vi.fn(),
  getCategories: vi.fn(),
  getRecoverySummary: vi.fn(),
  getJobCapabilities: vi.fn(),
  getAppVersion: vi.fn(),
  getDesktopPreferences: vi.fn(),
  subscribeEvents: vi.fn(),
  hasShutdown: vi.fn(),
  getShutdownPlan: vi.fn(),
  setShutdownPlan: vi.fn(),
  shutDownNow: vi.fn(),
  onShutdownPlanChanged: vi.fn(),
}));
const m = vi.mocked(api);

/** The core. It counts the seconds itself, and reports only when the warning begins or ends. */
const core = {
  enabled: false,
  shutsDownAt: 0,
  problem: undefined as string | undefined,
  report: () => {},
  plan() {
    const secondsLeft = this.shutsDownAt && Math.ceil((this.shutsDownAt - Date.now()) / 1000);
    return { enabled: this.enabled, secondsLeft, problem: this.problem };
  },
  warn(seconds: number) {
    this.enabled = true;
    this.shutsDownAt = Date.now() + seconds * 1000;
  },
  end(problem?: string) {
    Object.assign(this, { enabled: false, shutsDownAt: 0, problem });
  },
};

const running = {
  id: 'a', name: 'film.mkv', source: 'https://example.com/film.mkv', status: 'downloading', type: 'direct',
  progress: 5, completedBytes: 5, totalBytes: 100, createdAt: '2027-01-04T10:00:00Z', updatedAt: '2027-01-04T10:00:00Z',
} as Job;

const wait = (ms = 0) => act(async () => void (await vi.advanceTimersByTimeAsync(ms)));
const click = async (role: 'button' | 'checkbox', name: string) => {
  fireEvent.click(screen.getByRole(role, { name }));
  await wait();
};
const report = async () => {
  core.report();
  await wait();
};
const shutdownSwitch = () => screen.queryByRole('checkbox', { name: 'Shut down when finished' });
const warning = () => screen.queryByRole('alertdialog', { name: 'All downloads are finished.' });

async function open(jobs: Job[] = [running]) {
  const queue = { maxConcurrentDownloads: 3, runningDownloads: 1, queuedDownloads: 0, pausedDownloads: 0, items: [] };
  m.getSyncSnapshot.mockResolvedValue({ cursor: 1, jobs, queue, timestamp: '' });
  m.getQueueSnapshot.mockResolvedValue(queue);
  render(<App />);
  await wait();
}

beforeEach(() => {
  vi.useFakeTimers();
  vi.clearAllMocks();
  core.end();
  m.getSettings.mockResolvedValue({} as never);
  m.getCategories.mockResolvedValue([]);
  m.getRecoverySummary.mockRejectedValue(new Error('none'));
  m.getJobCapabilities.mockRejectedValue(new Error('none'));
  m.getAppVersion.mockResolvedValue(null);
  m.getDesktopPreferences.mockResolvedValue(null);
  m.subscribeEvents.mockReturnValue({ close: () => {} });
  m.hasShutdown.mockReturnValue(true);
  m.getShutdownPlan.mockImplementation(async () => core.plan());
  m.setShutdownPlan.mockImplementation(async (enabled) => {
    core.end();
    core.enabled = enabled;
    return core.plan();
  });
  m.shutDownNow.mockResolvedValue(undefined);
  m.onShutdownPlanChanged.mockImplementation((listener) => {
    core.report = listener;
    return () => {};
  });
  vi.spyOn(console, 'warn').mockImplementation(() => {});
});

afterEach(() => vi.useRealTimers());

describe('shutting the PC down when everything is finished', () => {
  it('is switched on and off in the list of downloads', async () => {
    await open();
    expect(shutdownSwitch()).not.toBeChecked();
    await click('checkbox', 'Shut down when finished');
    expect(m.setShutdownPlan).toHaveBeenLastCalledWith(true);
    expect(shutdownSwitch()).toBeChecked();
    await click('checkbox', 'Shut down when finished');
    expect(m.setShutdownPlan).toHaveBeenLastCalledWith(false);
    expect(shutdownSwitch()).not.toBeChecked();
    expect(warning()).toBeNull();
  });

  it('says why it is not possible at the moment, until it is', async () => {
    m.setShutdownPlan.mockRejectedValueOnce(new Error('Nothing is being downloaded at the moment.'));
    await open();
    await click('checkbox', 'Shut down when finished');
    expect(screen.getByRole('alert')).toHaveTextContent('Nothing is being downloaded at the moment.');
    expect(shutdownSwitch()).not.toBeChecked();
    await click('checkbox', 'Shut down when finished');
    expect(screen.queryByRole('alert')).toBeNull();
    expect(shutdownSwitch()).toBeChecked();
  });

  it('warns first and counts the seconds down; Cancel keeps the PC on', async () => {
    await open();
    await click('checkbox', 'Shut down when finished');
    core.warn(57);
    await report();
    expect(warning()).toHaveAccessibleDescription('The PC shuts down in 57 seconds.');
    const cancel = screen.getByRole('button', { name: 'Cancel' });
    expect(cancel).toHaveFocus();
    await wait(1_000);
    expect(warning()).toHaveAccessibleDescription('The PC shuts down in 56 seconds.');
    await wait(55_000);
    expect(warning()).toHaveAccessibleDescription('The PC shuts down in 1 second.');
    expect(cancel).toHaveFocus();

    await click('button', 'Cancel');
    expect(m.setShutdownPlan).toHaveBeenLastCalledWith(false);
    expect(warning()).toBeNull();
    expect(shutdownSwitch()).not.toBeChecked();
    expect(m.shutDownNow).not.toHaveBeenCalled();
  });

  it('warns over every other dialog, and Escape is Cancel', async () => {
    await open();
    await click('button', 'Settings');
    core.warn(60);
    await report();
    fireEvent.keyDown(document.activeElement!, { key: 'Escape' });
    await wait();
    expect(m.setShutdownPlan).toHaveBeenCalledExactlyOnceWith(false);
    expect(warning()).toBeNull();
    expect(screen.getByRole('dialog', { name: 'Settings' })).toBeInTheDocument();
  });

  it('can be done at once', async () => {
    core.warn(40);
    await open([{ ...running, status: 'completed' }]); // the window was opened during the warning
    expect(warning()).toHaveAccessibleDescription('The PC shuts down in 40 seconds.');
    await click('button', 'Shut down now');
    expect(m.shutDownNow).toHaveBeenCalledTimes(1);
    expect(screen.getByRole('button', { name: 'Shut down now' })).toBeDisabled();
    core.end();
    await report();
    expect(warning()).toBeNull();
    expect(shutdownSwitch()).toBeNull();
  });

  it('goes on waiting when something is downloaded again', async () => {
    core.warn(60);
    await open();
    expect(warning()).not.toBeNull();
    core.shutsDownAt = 0;
    await wait(1_000); // also when the event is lost
    expect(warning()).toBeNull();
    expect(shutdownSwitch()).toBeChecked();
    m.getShutdownPlan.mockClear();
    await wait(5_000);
    expect(m.getShutdownPlan).not.toHaveBeenCalled();
  });

  it('says once why the PC was not shut down', async () => {
    const problem = 'The PC could not be shut down: another user is signed in on this PC.';
    await open();
    core.warn(1);
    await report();
    core.end(problem);
    await report();
    expect(warning()).toBeNull();
    expect(screen.getByRole('alert')).toHaveTextContent(problem);

    await click('button', 'Dismiss error');
    await report();
    expect(screen.queryByRole('alert')).toBeNull();

    // The next attempt can fail for the same reason.
    await click('checkbox', 'Shut down when finished');
    core.end(problem);
    await report();
    expect(screen.getByRole('alert')).toHaveTextContent(problem);
  });

  it('is not offered in the browser version', async () => {
    m.hasShutdown.mockReturnValue(false);
    m.getShutdownPlan.mockResolvedValue(null);
    await open();
    expect(screen.getByText('film.mkv')).toBeInTheDocument();
    expect(shutdownSwitch()).toBeNull();
  });
});
