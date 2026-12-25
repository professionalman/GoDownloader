import { memo } from 'react';
import { act, fireEvent, render, screen } from '@testing-library/react';
import { beforeEach, expect, it, vi } from 'vitest';
import type { JobCardProps } from './components/job-card/JobCard';
import type { Job } from './types';
import * as api from './api';
import App from './App';

const drawn: string[] = [];

vi.mock('./components/JobCard', () => ({
  JobCard: memo((props: JobCardProps) => {
    drawn.push(props.job.id);
    return <li>{props.job.id}</li>;
  }),
}));
vi.mock('./api', async (original) => ({
  ...(await original<typeof api>()),
  getSyncSnapshot: vi.fn(),
  getQueueSnapshot: vi.fn(),
  getSettings: vi.fn(),
  getCategories: vi.fn(),
  getRecoverySummary: vi.fn(),
  getAppVersion: vi.fn(),
  subscribeEvents: vi.fn(),
  createJob: vi.fn(),
  resolveCapabilities: vi.fn(),
}));
const m = vi.mocked(api);

function job(id: string, completedBytes = 0): Job {
  const time = '2026-08-04T10:00:00Z';
  return { id, name: id, status: 'downloading', type: 'direct', completedBytes, categoryId: 'c', createdAt: time, updatedAt: time } as Job;
}

let onEvent: Parameters<typeof api.subscribeEvents>[0]['onEvent'];

beforeEach(() => {
  const queue = { maxConcurrentDownloads: 3, runningDownloads: 3, queuedDownloads: 0, pausedDownloads: 0, items: [] };
  m.getSyncSnapshot.mockResolvedValue({ cursor: 1, jobs: [job('a'), job('b'), job('c')], queue, timestamp: '' });
  m.getQueueSnapshot.mockResolvedValue(queue);
  m.getSettings.mockResolvedValue({} as never);
  m.getCategories.mockResolvedValue([]);
  m.getRecoverySummary.mockRejectedValue(new Error('none'));
  m.getAppVersion.mockResolvedValue(null as never);
  m.resolveCapabilities.mockRejectedValue(new Error('unknown'));
  m.subscribeEvents.mockImplementation((options) => {
    onEvent = options.onEvent;
    return { close: () => {} };
  });
  vi.spyOn(console, 'warn').mockImplementation(() => {});
});

it('progress of one download does not draw the cards of all the others again', async () => {
  render(<App />);
  await screen.findByText('a');
  await act(async () => {});
  drawn.length = 0;
  act(() => onEvent('job.progress', job('b', 10)));
  act(() => onEvent('job.progress', job('b', 20)));
  expect(drawn).toEqual(['b', 'b']);
});

it('shows a failed link and its error after the user looked at the queue meanwhile', async () => {
  let fail!: (reason: Error) => void;
  m.createJob.mockReturnValue(new Promise((_resolve, reject) => { fail = reject; }));
  render(<App />);
  await screen.findByText('a');
  const link = 'https://example.com/big.iso';
  fireEvent.change(document.getElementById('download-sources')!, { target: { value: link } });
  fireEvent.submit(screen.getByRole('form', { name: 'Add downloads' }));
  expect(m.createJob).toHaveBeenCalled();

  const goTo = (name: RegExp) => fireEvent.click(screen.getAllByRole('button', { name })[0]);
  goTo(/^Queue/);
  expect(screen.queryByRole('form')).toBeNull();
  await act(async () => fail(new Error('Not enough free space.')));

  goTo(/^Downloads/);
  expect(screen.getByRole('alert')).toHaveTextContent('Not enough free space.');
  expect(document.getElementById('download-sources')).toHaveValue(link);
});
