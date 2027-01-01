import { act, fireEvent, render, screen, within } from '@testing-library/react';
import { beforeEach, expect, it, vi } from 'vitest';
import * as api from './api';
import App from './App';
import type { ChecksumResult, Job } from './types';

vi.mock('./api', async (original) => ({
  ...(await original<typeof api>()),
  getSyncSnapshot: vi.fn(),
  getQueueSnapshot: vi.fn(),
  getSettings: vi.fn(),
  getCategories: vi.fn(),
  getRecoverySummary: vi.fn(),
  getAppVersion: vi.fn(),
  subscribeEvents: vi.fn(),
  getJobCapabilities: vi.fn(),
  compareJobChecksum: vi.fn(),
}));
const m = vi.mocked(api);

const job = (id: string, name: string, overrides: Partial<Job> = {}) => ({
  id, name, source: `https://example.com/${name}`, type: 'download', engine: 'native_http', status: 'completed', progress: 100,
  completedBytes: 10, totalBytes: 10, speedBytesPerSecond: 0, etaSeconds: 0, finalPath: `C:\\Downloads\\${name}`,
  createdAt: '2027-01-02T10:00:00Z', updatedAt: '2027-01-02T10:00:00Z', ...overrides,
}) as Job;

let finish!: (result: ChecksumResult) => void;

beforeEach(() => {
  vi.clearAllMocks();
  const queue = { maxConcurrentDownloads: 3, runningDownloads: 0, queuedDownloads: 0, pausedDownloads: 0, items: [] };
  const jobs = [job('big', 'big.iso'), job('other', 'other.zip', { status: 'failed', finalPath: '' })];
  m.getSyncSnapshot.mockResolvedValue({ cursor: 1, jobs, queue, timestamp: '' });
  m.getQueueSnapshot.mockResolvedValue(queue);
  m.getSettings.mockResolvedValue({} as never);
  m.getCategories.mockResolvedValue([]);
  m.getRecoverySummary.mockRejectedValue(new Error('none'));
  m.getAppVersion.mockResolvedValue(null as never);
  m.subscribeEvents.mockReturnValue({ close: () => {} });
  m.getJobCapabilities.mockRejectedValue(new Error('none'));
  m.compareJobChecksum.mockImplementation((_id, _text, signal) => new Promise((resolve, reject) => {
    finish = resolve;
    signal.addEventListener('abort', () => reject(new Error('aborted')));
  }));
  vi.spyOn(console, 'warn').mockImplementation(() => {});
});

const goTo = (view: RegExp) =>
  fireEvent.click(within(screen.getByRole('navigation', { name: 'Main navigation' })).getByRole('button', { name: view }));
const filter = (name: RegExp) =>
  fireEvent.click(within(screen.getByRole('group', { name: 'Filter downloads' })).getByRole('button', { name }));
const search = (text: string) => fireEvent.change(screen.getByLabelText('Search downloads'), { target: { value: text } });
const card = (name: string) => within(screen.getByText(name).closest('li')!);
const field = () => screen.queryByRole('textbox', { name: 'Compare with the checksum from the website:' });

/** Compares big.iso and returns the signal that stops it. */
async function compareBigFile() {
  render(<App />);
  await screen.findByText('big.iso');
  fireEvent.click(card('big.iso').getByRole('button', { name: 'Show details' }));
  fireEvent.change(field()!, { target: { value: 'ba78' } });
  fireEvent.click(screen.getByRole('button', { name: 'Compare' }));
  expect(screen.getByText('Reading the file…')).toBeVisible();
  return m.compareJobChecksum.mock.calls[0][2];
}

const ways: [string, () => void, () => void][] = [
  ['the queue', () => goTo(/Queue/), () => goTo(/Downloads/)],
  ['another filter', () => filter(/Failed/), () => filter(/All/)],
  ['a filter without downloads', () => filter(/Cancelled/), () => filter(/All/)],
  ['a search', () => search('other'), () => search('')],
];

it.each(ways)('a comparison goes on behind %s', async (_, leave, comeBack) => {
  const signal = await compareBigFile();

  leave();
  expect(field()).not.toBeInTheDocument(); // hidden
  comeBack();
  expect(field()).toHaveValue('ba78');
  expect(screen.getByText('Reading the file…')).toBeVisible();

  leave();
  expect(signal.aborted).toBe(false);
  await act(async () => finish({ algorithm: 'SHA-256', checksum: 'ba78', matches: true }));
  comeBack();
  expect(field()).toHaveValue('ba78');
  expect(screen.getByText(/It arrived unchanged/)).toBeVisible();
  expect(m.compareJobChecksum).toHaveBeenCalledTimes(1);
});

it('only a card with open details stays behind a filter, until they are closed', async () => {
  const signal = await compareBigFile();
  filter(/Failed/);
  expect(screen.getByText('big.iso')).not.toBeVisible();
  filter(/Completed/);
  expect(screen.queryByText('other.zip')).not.toBeInTheDocument();

  fireEvent.click(card('big.iso').getByRole('button', { name: 'Hide details' }));
  expect(signal.aborted).toBe(true);
  filter(/Failed/);
  expect(screen.queryByText('big.iso')).not.toBeInTheDocument();
});

it('hidden cards are not counted or selected', async () => {
  await compareBigFile();
  filter(/Failed/);
  fireEvent.click(screen.getByRole('checkbox', { name: 'Select visible' }));
  expect(screen.getByText('other.zip').closest('li')!.querySelector('input')).toBeChecked();
  expect(screen.getByText('big.iso').closest('li')!.querySelector('input')).not.toBeChecked();
});

it('a deleted download stops its comparison and leaves nothing behind', async () => {
  const signal = await compareBigFile();
  filter(/Failed/);
  const { onEvent } = m.subscribeEvents.mock.calls.at(-1)![0];
  act(() => onEvent('job.deleted', job('big', 'big.iso'), 2));
  expect(signal.aborted).toBe(true);
  expect(screen.queryByText('big.iso')).not.toBeInTheDocument();
});
