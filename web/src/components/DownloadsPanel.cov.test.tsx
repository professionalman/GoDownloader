import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { Job, QueueSnapshot } from '../types';
import * as api from '../api';
import { formatClock } from '../downloadUi';
import { DownloadsPanel } from './DownloadsPanel';

vi.mock('../api', async () => {
  const actual = await vi.importActual<typeof import('../api')>('../api');
  return { ...actual, getJobCapabilities: vi.fn() };
});

function makeJob(overrides: Partial<Job>): Job {
  return {
    id: 'j',
    name: 'Job',
    source: 'https://example.com/a',
    type: 'download',
    engine: 'aria2',
    status: 'downloading',
    progress: 0,
    completedBytes: 0,
    totalBytes: 0,
    speedBytesPerSecond: 0,
    etaSeconds: 0,
    networkPolicy: {
      downloadLimitBytesPerSecond: 0,
      proxy: { mode: 'disabled' },
      retryPolicy: { maxAttempts: 3, retryWaitSeconds: 5 },
      timeoutPolicy: { connectTimeoutSeconds: 30, requestTimeoutSeconds: 60 },
    },
    effectiveDownloadLimitBytesPerSecond: 0,
    createdAt: '2026-08-04T10:00:00Z',
    updatedAt: '2026-08-04T10:00:00Z',
    ...overrides,
  } as Job;
}

const jobs: Job[] = [
  makeJob({ id: 'd1', name: 'Alpha', status: 'downloading', speedBytesPerSecond: 1000 }),
  makeJob({ id: 'd2', name: 'Bravo', status: 'downloading' }),
  makeJob({ id: 'q1', name: 'Charlie', status: 'queued' }),
  makeJob({ id: 'f1', name: 'Delta', status: 'failed' }),
];

function renderPanel(overrides: Partial<Parameters<typeof DownloadsPanel>[0]> = {}) {
  const props = {
    jobs,
    initialLoading: false,
    selectedIds: new Set<string>(),
    queueSnapshot: null as QueueSnapshot | null,
    onToggleSelect: vi.fn(),
    onSelectVisible: vi.fn(),
    onBulkAction: vi.fn(),
    onClearSelection: vi.fn(),
    onCancel: vi.fn(),
    onPause: vi.fn(),
    onResume: vi.fn(),
    onRetry: vi.fn(),
    onOpenFolder: vi.fn(),
    onSelectFormat: vi.fn(),
    onSelectTorrentFiles: vi.fn(),
    onStopSeeding: vi.fn(),
    onJobUpdated: vi.fn(),
    ...overrides,
  };
  const { rerender } = render(<DownloadsPanel {...props} />);
  return { ...props, hide: (hidden: boolean) => rerender(<DownloadsPanel {...props} hidden={hidden} />) };
}

describe('DownloadsPanel coverage', () => {
  beforeEach(() => {
    vi.mocked(api.getJobCapabilities).mockReset();
    vi.mocked(api.getJobCapabilities).mockRejectedValue(new Error('offline'));
  });

  it('summarises speed, queued count from jobs when no snapshot, and failures', () => {
    renderPanel();
    const status = screen.getByLabelText('Transfer status');
    expect(status).toHaveTextContent('2downloading · 1.0 KB/s');
    expect(status).toHaveTextContent('1queued');
    expect(status).toHaveTextContent('1failed');
    expect(status).toHaveTextContent('0 completed');
  });

  it('selects all visible jobs of the chosen filter, excluding the failed one', () => {
    const p1 = renderPanel();
    fireEvent.click(screen.getByRole('button', { name: /^Active/ }));
    fireEvent.click(screen.getByRole('checkbox', { name: 'Select visible' }));
    expect(p1.onSelectVisible).toHaveBeenCalledTimes(1);
    expect(p1.onSelectVisible).toHaveBeenCalledWith(['d1', 'd2', 'q1']);
  });

  it('deselects visible jobs with onDeselectVisible when all are selected', () => {
    const onDeselectVisible = vi.fn();
    const p = renderPanel({ selectedIds: new Set(['d1', 'd2', 'q1', 'f1']), onDeselectVisible });
    fireEvent.click(screen.getByRole('checkbox', { name: 'Deselect visible' }));
    expect(onDeselectVisible).toHaveBeenCalledWith(['d1', 'd2', 'q1', 'f1']);
    expect(p.onSelectVisible).not.toHaveBeenCalled();
  });

  it('falls back to onSelectVisible([]) for deselect when no deselect handler exists', () => {
    const p = renderPanel({ selectedIds: new Set(['d1', 'd2', 'q1', 'f1']) });
    fireEvent.click(screen.getByRole('checkbox', { name: 'Deselect visible' }));
    expect(p.onSelectVisible).toHaveBeenCalledWith([]);
  });

  it('searches, shows a query-specific empty state and clears from both buttons', () => {
    renderPanel();
    const search = screen.getByLabelText('Search downloads');
    fireEvent.change(search, { target: { value: '  zulu ' } });
    expect(screen.getByText('No downloads match "zulu"')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Clear search filter' }));
    expect(search).toHaveValue('');
    expect(screen.getByText('Alpha')).toBeInTheDocument();

    fireEvent.change(search, { target: { value: 'bravo' } });
    expect(screen.queryByText('Alpha')).not.toBeInTheDocument();
    expect(screen.getByText('Bravo')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Clear search' }));
    expect(search).toHaveValue('');
    expect(screen.getByText('Alpha')).toBeInTheDocument();
  });

  it('shows the cancelled-filter empty state', () => {
    renderPanel();
    fireEvent.click(screen.getByRole('button', { name: /^Cancelled/ }));
    expect(screen.getByText('No cancelled downloads')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: /^Failed/ }));
    expect(screen.getByText('Delta')).toBeInTheDocument();
  });

  it('keeps every download in its place when one of them finishes', () => {
    const names = () => screen.getAllByText(/^(Alpha|Bravo|Charlie|Delta)$/).map((node) => node.textContent);
    const props = renderPanel();
    expect(names()).toEqual(['Alpha', 'Bravo', 'Charlie', 'Delta']);
    cleanup();
    render(<DownloadsPanel {...props} jobs={jobs.map((job) => (job.id === 'd1' ? { ...job, status: 'completed' } : job))} />);
    expect(names()).toEqual(['Alpha', 'Bravo', 'Charlie', 'Delta']);
  });

  it('shows 100 downloads first and more on request; "Select visible" takes only the shown ones', () => {
    const many = Array.from({ length: 250 }, (_, i) => makeJob({ id: `m${i}`, name: `Many ${i}`, status: 'completed' }));
    const p = renderPanel({ jobs: many });
    expect(screen.getAllByText(/^Many /)).toHaveLength(100);
    fireEvent.click(screen.getByRole('checkbox', { name: 'Select visible' }));
    expect(p.onSelectVisible).toHaveBeenCalledWith(many.slice(0, 100).map((job) => job.id));

    fireEvent.click(screen.getByRole('button', { name: 'Show 100 more' }));
    expect(screen.getAllByText(/^Many /)).toHaveLength(200);
    fireEvent.click(screen.getByRole('button', { name: 'Show 50 more' }));
    expect(screen.getAllByText(/^Many /)).toHaveLength(250);
    expect(screen.queryByRole('button', { name: /^Show \d/ })).toBeNull();

    // Another filter starts from the top again.
    fireEvent.click(screen.getByRole('button', { name: /^Completed/ }));
    expect(screen.getAllByText(/^Many /)).toHaveLength(100);
  }, 30_000);

  it('shows 100 downloads again after a look at the queue', () => {
    const many = Array.from({ length: 150 }, (_, i) => makeJob({ id: `m${i}`, name: `Many ${i}`, status: 'completed' }));
    const p = renderPanel({ jobs: many });
    fireEvent.click(screen.getByRole('button', { name: 'Show 50 more' }));
    expect(screen.getAllByText(/^Many /)).toHaveLength(150);
    p.hide(true);
    p.hide(false);
    expect(screen.getAllByText(/^Many /)).toHaveLength(100);
  }, 30_000);

  it('offers "Clear finished" only where finished downloads are listed', () => {
    const onClearFinished = vi.fn();
    renderPanel({ jobs: [...jobs, makeJob({ id: 'c1', name: 'Echo', status: 'cancelled' })], onClearFinished });
    fireEvent.click(screen.getByRole('button', { name: 'Clear finished' }));
    expect(onClearFinished).toHaveBeenCalledTimes(1);
    fireEvent.click(screen.getByRole('button', { name: /^Failed/ }));
    expect(screen.queryByRole('button', { name: 'Clear finished' })).toBeNull();
    cleanup();
    renderPanel({ onClearFinished });
    expect(screen.queryByRole('button', { name: 'Clear finished' })).toBeNull();
  });

  it('shows the place of a waiting download, and when the download times begin', async () => {
    const begin = new Date(Date.now() + 60 * 60 * 1000);
    const entry = { position: 0, action: 'resume' as const, enqueuedAt: '', updatedAt: '', waitingReason: 'waiting_for_hours' };
    const onRunNow = vi.fn();
    renderPanel({
      onRunNow,
      queueSnapshot: {
        maxConcurrentDownloads: 3,
        runningDownloads: 2,
        queuedDownloads: 1,
        pausedDownloads: 0,
        hoursBeginAt: begin.toISOString(),
        items: [{ ...entry, jobId: 'q1', job: jobs[2] }],
      },
    });
    expect(screen.getByText('Position #1')).toBeInTheDocument();
    expect(screen.getByText(`· Waits until ${formatClock(begin)}`)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Start now' }));
    await waitFor(() => expect(onRunNow).toHaveBeenCalledExactlyOnceWith('q1'));
  });

  it('offers to shut the PC down only where that works, while something is unfinished or it is planned', () => {
    const name = 'Shut down when finished';
    const onPlanShutdown = vi.fn();
    renderPanel({ onPlanShutdown });
    fireEvent.click(screen.getByRole('checkbox', { name }));
    expect(onPlanShutdown).toHaveBeenLastCalledWith(true);
    // Also where no download is listed.
    fireEvent.click(screen.getByRole('button', { name: /^Cancelled/ }));
    expect(screen.getByRole('checkbox', { name })).not.toBeChecked();
    cleanup();

    renderPanel({ onPlanShutdown, shutdownPlanned: true, jobs: [jobs[3]] });
    expect(screen.getByRole('checkbox', { name })).toBeChecked();
    fireEvent.click(screen.getByRole('checkbox', { name }));
    expect(onPlanShutdown).toHaveBeenLastCalledWith(false);
    cleanup();

    const ended = (['failed', 'completed', 'cancelled', 'paused', 'seeding', 'awaiting_selection'] as const).map((status) =>
      makeJob({ id: status, status }),
    );
    renderPanel({ onPlanShutdown, jobs: ended });
    expect(screen.queryByRole('checkbox', { name })).toBeNull();
    cleanup();

    renderPanel(); // the browser version
    expect(screen.queryByRole('checkbox', { name })).toBeNull();
  });

  it('shows the generic empty state for All when there are no jobs at all', () => {
    renderPanel({ jobs: [] });
    fireEvent.click(screen.getByRole('button', { name: /^All/ }));
    expect(screen.getByText('No downloads found')).toBeInTheDocument();
    expect(screen.queryByRole('checkbox')).not.toBeInTheDocument();
  });
});
