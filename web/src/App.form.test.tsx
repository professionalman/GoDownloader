import { act, fireEvent, render, screen, within } from '@testing-library/react';
import { beforeEach, expect, it, vi } from 'vitest';
import * as api from './api';
import App from './App';

vi.mock('./api', async (original) => ({
  ...(await original<typeof api>()),
  getSyncSnapshot: vi.fn(),
  getQueueSnapshot: vi.fn(),
  getSettings: vi.fn(),
  getCategories: vi.fn(),
  getRecoverySummary: vi.fn(),
  getAppVersion: vi.fn(),
  subscribeEvents: vi.fn(),
  resolveCapabilities: vi.fn(),
  createJob: vi.fn(),
}));
const m = vi.mocked(api);

beforeEach(() => {
  const queue = { maxConcurrentDownloads: 3, runningDownloads: 0, queuedDownloads: 0, pausedDownloads: 0, items: [] };
  m.getSyncSnapshot.mockResolvedValue({ cursor: 1, jobs: [], queue, timestamp: '' });
  m.getQueueSnapshot.mockResolvedValue(queue);
  m.getSettings.mockResolvedValue({} as never);
  m.getCategories.mockResolvedValue([]);
  m.getRecoverySummary.mockRejectedValue(new Error('none'));
  m.getAppVersion.mockResolvedValue(null as never);
  m.subscribeEvents.mockReturnValue({ close: () => {} });
  m.resolveCapabilities.mockRejectedValue(new Error('none'));
  vi.spyOn(console, 'warn').mockImplementation(() => {});
});

const goTo = (view: RegExp) =>
  fireEvent.click(within(screen.getByRole('navigation', { name: 'Main navigation' })).getByRole('button', { name: view }));

it('a refused link and its reason are still there after a look at the queue, also when the answer came meanwhile', async () => {
  let refuse!: (reason: Error) => void;
  m.createJob.mockReturnValue(new Promise((_, reject) => { refuse = reject; }));
  render(<App />);
  await act(async () => {});
  fireEvent.change(screen.getByLabelText('Download source'), { target: { value: 'sftp://bad' } });
  fireEvent.click(screen.getByRole('button', { name: 'Start' }));

  goTo(/Queue/);
  expect(screen.queryByRole('form', { name: 'Add downloads' })).not.toBeInTheDocument(); // hidden
  await act(async () => refuse(new Error('Only web links work.')));

  for (let visit = 0; visit < 2; visit++) {
    goTo(/Downloads/);
    const form = within(screen.getByRole('form', { name: 'Add downloads' }));
    expect(form.getByLabelText('Download source')).toHaveValue('sftp://bad');
    expect(form.getByRole('alert')).toHaveTextContent('Only web links work.');
    goTo(/Queue/);
  }
});
