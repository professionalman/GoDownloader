import { fireEvent, render, screen } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { Job, QueueSnapshot } from '../types';
import * as api from '../api';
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
  render(<DownloadsPanel {...props} />);
  return props;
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

  it('selects all visible (active-filter) jobs, excluding the failed one', () => {
    const p1 = renderPanel();
    fireEvent.click(screen.getByRole('checkbox', { name: 'Select visible' }));
    expect(p1.onSelectVisible).toHaveBeenCalledTimes(1);
    expect(p1.onSelectVisible).toHaveBeenCalledWith(['d1', 'd2', 'q1']);
  });

  it('deselects visible jobs with onDeselectVisible when all are selected', () => {
    const onDeselectVisible = vi.fn();
    const p = renderPanel({ selectedIds: new Set(['d1', 'd2', 'q1']), onDeselectVisible });
    fireEvent.click(screen.getByRole('checkbox', { name: 'Deselect visible' }));
    expect(onDeselectVisible).toHaveBeenCalledWith(['d1', 'd2', 'q1']);
    expect(p.onSelectVisible).not.toHaveBeenCalled();
  });

  it('falls back to onSelectVisible([]) for deselect when no deselect handler exists', () => {
    const p = renderPanel({ selectedIds: new Set(['d1', 'd2', 'q1']) });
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

  it('shows the generic empty state for All when there are no jobs at all', () => {
    renderPanel({ jobs: [] });
    fireEvent.click(screen.getByRole('button', { name: /^All/ }));
    expect(screen.getByText('No downloads found')).toBeInTheDocument();
    expect(screen.queryByRole('checkbox')).not.toBeInTheDocument();
  });
});
