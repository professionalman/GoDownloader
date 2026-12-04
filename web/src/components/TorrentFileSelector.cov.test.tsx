import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { Job, SeedingPolicy, TorrentFile } from '../types';
import * as api from '../api';
import { ApiResponseError } from '../api';
import { TorrentFileSelector, formatDiskSpaceError } from './TorrentFileSelector';

vi.mock('../api', async () => {
  const actual = await vi.importActual<typeof import('../api')>('../api');
  return { ...actual, getTorrentFiles: vi.fn() };
});

const files: TorrentFile[] = [
  { index: 0, path: 'movie.mkv', size: 2 * 1024 * 1024, progress: 0, priority: 'normal', selected: true },
  { index: 1, path: 'extras/sample.mkv', size: 1024, progress: 0, priority: 'normal', selected: true },
  { index: 2, path: 'readme.txt', size: 0, progress: 0, priority: 'normal', selected: false },
];

function makeJob(policy?: SeedingPolicy): Job {
  return {
    id: 'tj', name: 'Big Torrent', type: 'torrent', status: 'awaiting_selection',
    source: 'magnet:test', progress: 0, totalBytes: 0, completedBytes: 0,
    speedBytesPerSecond: 0, etaSeconds: 0, engine: 'qbittorrent',
    networkPolicy: {
      downloadLimitBytesPerSecond: 0, proxy: { mode: 'disabled' },
      retryPolicy: { maxAttempts: 0, retryWaitSeconds: 0 },
      timeoutPolicy: { connectTimeoutSeconds: 0, requestTimeoutSeconds: 0 },
    },
    effectiveDownloadLimitBytesPerSecond: 0, seedingPolicy: policy,
    createdAt: '2026-01-01T00:00:00Z', updatedAt: '2026-01-01T00:00:00Z',
  } as Job;
}

async function renderLoaded(onStart = vi.fn().mockResolvedValue(undefined), policy?: SeedingPolicy) {
  const onClose = vi.fn();
  render(<TorrentFileSelector job={makeJob(policy)} onStart={onStart} onClose={onClose} />);
  await screen.findByText('movie.mkv');
  return { onStart, onClose };
}

beforeEach(() => {
  vi.mocked(api.getTorrentFiles).mockReset();
  vi.mocked(api.getTorrentFiles).mockResolvedValue(files.map((f) => ({ ...f })));
});

describe('formatDiskSpaceError', () => {
  it('formats the structured backend message with human sizes', () => {
    const msg = 'INSUFFICIENT_DISK_SPACE: insufficient free space in D:\\ (free: 1024, required: 2097152, reserve: 0, remaining: 3145728)';
    expect(formatDiskSpaceError(msg)).toBe(
      ['Insufficient disk space', 'Available: 1.0 KiB', 'Selected remaining: 3.0 MiB', 'Reserved: 0 B', 'Required: 2.0 MiB'].join('\n'),
    );
  });

  it('falls back to the raw message when the format is unrecognised', () => {
    expect(formatDiskSpaceError('disk full')).toBe('Insufficient disk space\ndisk full');
  });
});

describe('TorrentFileSelector coverage', () => {
  it('shows size summaries and toggles selections and priorities', async () => {
    const { onStart } = await renderLoaded();
    expect(screen.getByText('3 files · 2.0 MB total · 2 selected')).toBeInTheDocument();
    const everyBox = screen.getByLabelText('Select every torrent file');
    expect(everyBox).not.toBeChecked();

    fireEvent.click(screen.getByLabelText('Select readme.txt'));
    expect(everyBox).toBeChecked();
    fireEvent.click(screen.getByLabelText('Select extras/sample.mkv'));
    expect(screen.getByText('3 files · 2.0 MB total · 2 selected')).toBeInTheDocument();

    const [moviePriority] = screen.getAllByRole('combobox');
    fireEvent.change(moviePriority, { target: { value: 'maximum' } });

    fireEvent.click(screen.getByRole('button', { name: 'Start Download' }));
    await waitFor(() => expect(onStart).toHaveBeenCalledTimes(1));
    expect(onStart.mock.calls[0][0]).toBe('tj');
    expect(onStart.mock.calls[0][1]).toEqual([
      { index: 0, priority: 'maximum' },
      { index: 1, priority: 'skip' },
      { index: 2, priority: 'normal' },
    ]);
  });

  it('select none disables start; select all and header checkbox re-select', async () => {
    await renderLoaded();
    fireEvent.click(screen.getByRole('button', { name: 'Select none' }));
    expect(screen.getByRole('button', { name: 'Start Download' })).toBeDisabled();
    expect(screen.getByText('0 B selected')).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Select all' }));
    expect(screen.getByLabelText('Select every torrent file')).toBeChecked();
    fireEvent.click(screen.getByLabelText('Select every torrent file'));
    expect(screen.getByLabelText('Select movie.mkv')).not.toBeChecked();
    fireEvent.click(screen.getByLabelText('Select every torrent file'));
    expect(screen.getByLabelText('Select movie.mkv')).toBeChecked();
  });

  it.each([
    ['duration', { mode: 'duration', timeLimitSeconds: 9000 }],
    ['ratio_or_duration', { mode: 'ratio_or_duration', ratioLimit: 3, timeLimitSeconds: 9000 }],
  ] as const)('submits %s seeding thresholds from edited inputs', async (mode, expected) => {
    const { onStart } = await renderLoaded();
    fireEvent.change(screen.getByLabelText('Seeding policy'), { target: { value: mode } });
    if (mode === 'ratio_or_duration') {
      fireEvent.change(screen.getByLabelText('Ratio target'), { target: { value: '3' } });
    } else {
      expect(screen.queryByLabelText('Ratio target')).not.toBeInTheDocument();
    }
    fireEvent.change(screen.getByLabelText('Active seeding hours'), { target: { value: '2.5' } });
    fireEvent.click(screen.getByRole('button', { name: 'Start Download' }));
    await waitFor(() => expect(onStart).toHaveBeenCalled());
    expect(onStart.mock.calls[0][2]).toEqual(expected);
  });

  it('uses the job policy for default thresholds', async () => {
    const { onStart } = await renderLoaded(undefined, { mode: 'ratio_or_duration', ratioLimit: 2, timeLimitSeconds: 7200 });
    expect(screen.getByLabelText('Ratio target')).toHaveValue(2);
    expect(screen.getByLabelText('Active seeding hours')).toHaveValue(2);
    fireEvent.click(screen.getByRole('button', { name: 'Start Download' }));
    await waitFor(() => expect(onStart).toHaveBeenCalled());
    expect(onStart.mock.calls[0][2]).toEqual({ mode: 'ratio_or_duration', ratioLimit: 2, timeLimitSeconds: 7200 });
  });

  it('formats insufficient disk space errors from the API', async () => {
    const onStart = vi.fn().mockRejectedValue(
      new ApiResponseError('INSUFFICIENT_DISK_SPACE', 'x (free: 0, required: 10, reserve: 0, remaining: 10)'),
    );
    await renderLoaded(onStart);
    fireEvent.click(screen.getByRole('button', { name: 'Start Download' }));
    const alert = await screen.findByTestId('torrent-submit-error');
    expect(alert.textContent).toBe('Insufficient disk space\nAvailable: 0 B\nSelected remaining: 10 B\nReserved: 0 B\nRequired: 10 B');
    expect(screen.getByRole('button', { name: 'Start Download' })).not.toBeDisabled();
  });

  it('stringifies non-Error rejections', async () => {
    const onStart = vi.fn().mockRejectedValue('plain failure');
    await renderLoaded(onStart);
    fireEvent.click(screen.getByRole('button', { name: 'Start Download' }));
    expect(await screen.findByTestId('torrent-submit-error')).toHaveTextContent('plain failure');
  });

  it('shows fetch errors, including a generic fallback for non-Errors', async () => {
    vi.mocked(api.getTorrentFiles).mockRejectedValueOnce('nope');
    render(<TorrentFileSelector job={makeJob()} onStart={vi.fn()} onClose={vi.fn()} />);
    expect(await screen.findByRole('alert')).toHaveTextContent('Failed to fetch torrent files');
    expect(screen.getByText('0 files · 0 B total · 0 selected')).toBeInTheDocument();
  });

  it('shows the API error message when fetching files fails', async () => {
    vi.mocked(api.getTorrentFiles).mockRejectedValueOnce(new Error('metadata timeout'));
    render(<TorrentFileSelector job={makeJob()} onStart={vi.fn()} onClose={vi.fn()} />);
    expect(await screen.findByRole('alert')).toHaveTextContent('metadata timeout');
  });

  it('closes on backdrop mousedown only, and via close/cancel buttons', async () => {
    const { onClose } = await renderLoaded();
    fireEvent.mouseDown(screen.getByRole('dialog'));
    expect(onClose).not.toHaveBeenCalled();
    fireEvent.mouseDown(screen.getByRole('presentation'));
    expect(onClose).toHaveBeenCalledTimes(1);
    fireEvent.click(screen.getByLabelText('Close torrent file selection'));
    fireEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    expect(onClose).toHaveBeenCalledTimes(3);
  });

  it('ignores backdrop clicks while submitting', async () => {
    const onStart = vi.fn(() => new Promise<void>(() => {}));
    const { onClose } = await renderLoaded(onStart);
    fireEvent.click(screen.getByRole('button', { name: 'Start Download' }));
    await screen.findByRole('button', { name: 'Starting…' });
    fireEvent.mouseDown(screen.getByRole('presentation'));
    expect(onClose).not.toHaveBeenCalled();
  });

  it('ignores stale file results after unmount', async () => {
    let resolve!: (f: TorrentFile[]) => void;
    vi.mocked(api.getTorrentFiles).mockReturnValueOnce(new Promise((r) => { resolve = r; }));
    const { unmount } = render(<TorrentFileSelector job={makeJob()} onStart={vi.fn()} onClose={vi.fn()} />);
    expect(screen.getByText(/Loading torrent metadata/)).toBeInTheDocument();
    expect(api.getTorrentFiles).toHaveBeenCalledWith('tj');
    const errSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    unmount();
    resolve(files);
    await Promise.resolve();
    await Promise.resolve();
    expect(screen.queryByText('movie.mkv')).not.toBeInTheDocument();
    // No late state update / act warning after unmount.
    expect(errSpy).not.toHaveBeenCalled();
    errSpy.mockRestore();
  });
});
