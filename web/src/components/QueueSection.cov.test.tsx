import { describe, it, expect, vi } from 'vitest';
import { render, screen, fireEvent, within } from '@testing-library/react';
import { QueueSection } from './QueueSection';
import { formatClock } from '../downloadUi';
import type { Job, QueuedJob, QueueSnapshot } from '../types';

function makeJob(overrides: Partial<Job> = {}): Job {
  return {
    id: 'job-1',
    name: 'Job One',
    source: 'https://example.com/a.bin',
    type: 'download',
    engine: 'aria2',
    status: 'queued',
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
    createdAt: '2026-08-04T12:00:00Z',
    updatedAt: '2026-08-04T12:01:00Z',
    ...overrides,
  } as Job;
}

function item(jobId: string, overrides: Partial<QueuedJob> = {}): QueuedJob {
  return {
    jobId,
    position: 0,
    action: 'start',
    enqueuedAt: '2026-08-04T12:00:00Z',
    updatedAt: '2026-08-04T12:00:00Z',
    ...overrides,
  };
}

function snapshot(items: QueuedJob[], overrides: Partial<QueueSnapshot> = {}): QueueSnapshot {
  return {
    maxConcurrentDownloads: 3,
    runningDownloads: 1,
    queuedDownloads: items.length,
    pausedDownloads: 0,
    items,
    ...overrides,
  };
}

function renderQueue(snap: QueueSnapshot | null) {
  const handlers = {
    onSetPriority: vi.fn(),
    onReorder: vi.fn(),
    onRunNow: vi.fn(),
    onPause: vi.fn(),
    onResume: vi.fn(),
    onCancel: vi.fn(),
  };
  render(<QueueSection snapshot={snap} {...handlers} />);
  return handlers;
}

describe('QueueSection', () => {
  it('shows a loading placeholder until a snapshot arrives', () => {
    renderQueue(null);
    expect(screen.getByText('Loading queue…')).toBeInTheDocument();
    expect(screen.queryByLabelText('Queue summary')).not.toBeInTheDocument();
  });

  it.each([
    { max: 3, running: 1, expected: '2' },
    { max: 2, running: 5, expected: '0' },
  ])('computes available slots max=$max running=$running -> $expected', ({ max, running, expected }) => {
    renderQueue(snapshot([], { maxConcurrentDownloads: max, runningDownloads: running, pausedDownloads: 4 }));
    const summary = screen.getByLabelText('Queue summary');
    const slotCard = within(summary).getByText('Available slots').closest('div')!.parentElement!;
    expect(within(slotCard).getByText(expected)).toBeInTheDocument();
    const pausedCard = within(summary).getByText('Paused').closest('div')!.parentElement!;
    expect(within(pausedCard).getByText('4')).toBeInTheDocument();
  });

  it('renders empty lanes with a placeholder message', () => {
    renderQueue(snapshot([]));
    for (const lane of ['High Priority', 'Normal Priority', 'Low Priority']) {
      const section = screen.getByRole('region', { name: lane });
      expect(within(section).getByText('No jobs waiting in this lane')).toBeInTheDocument();
      expect(within(section).getByText('0')).toBeInTheDocument();
    }
  });

  it('groups items into lanes by job priority, defaulting missing jobs to normal', () => {
    renderQueue(
      snapshot([
        item('h1', { position: 1, job: makeJob({ id: 'h1', name: 'High A', priority: 'high' }) }),
        item('orphan', { position: 0, action: 'resume' }),
        item('l1', { position: 3, job: makeJob({ id: 'l1', name: 'Low A', priority: 'low' }) }),
      ]),
    );
    const high = screen.getByRole('region', { name: 'High Priority' });
    expect(within(high).getByText('High A')).toBeInTheDocument();
    expect(within(high).getByText('Fresh start')).toBeInTheDocument();

    const normal = screen.getByRole('region', { name: 'Normal Priority' });
    // Orphan item: name falls back to jobId, action resume.
    expect(within(normal).getByTitle('orphan')).toBeInTheDocument();
    const orphanRow = within(normal).getByTitle('orphan').closest('li')!;
    expect(within(orphanRow).getByText('1')).toBeInTheDocument();
    expect(within(normal).getByText('Resume')).toBeInTheDocument();
    expect(within(normal).getByText('Waiting for an available download slot')).toBeInTheDocument();

    const low = screen.getByRole('region', { name: 'Low Priority' });
    expect(within(low).getByText('Low A')).toBeInTheDocument();
    const lowRow = within(low).getByTitle('Low A').closest('li')!;
    expect(within(lowRow).getByText('1')).toBeInTheDocument();
  });

  it('counts the places in a lane, whatever numbers are stored', () => {
    // 0 after "Start next"; downloads that were stopped by the download times all have the same number.
    renderQueue(snapshot([item('next', { position: 0 }), item('x', { position: 1 }), item('y', { position: 1 })]));
    const lane = screen.getByRole('region', { name: 'Normal Priority' });
    const places = within(lane).getAllByRole('listitem').map((row) => row.querySelector('.num')!.textContent);
    expect(places).toEqual(['1', '2', '3']);
  });

  it('says until when downloads wait and lets each of them start before', () => {
    const begin = new Date(Date.now() + 60 * 60 * 1000);
    const h = renderQueue(
      snapshot(
        [
          item('held', { waitingReason: 'waiting_for_hours', job: makeJob({ id: 'held', name: 'Held' }) }),
          item('next', { waitingReason: 'waiting_for_slot', job: makeJob({ id: 'next', name: 'Next' }) }),
          item('off', { waitingReason: 'paused_by_user', job: makeJob({ id: 'off', name: 'Off', status: 'paused' }) }),
        ],
        { hoursBeginAt: begin.toISOString() },
      ),
    );
    const row = (name: string) => within(screen.getByTitle(name).closest('li')!);

    expect(row('Held').getByText(`Waits until ${formatClock(begin)}`)).toBeInTheDocument();
    fireEvent.click(row('Held').getByRole('button', { name: 'Start now' }));
    expect(h.onRunNow).toHaveBeenLastCalledWith('held');

    expect(row('Next').getByText('Waiting for an available download slot')).toBeInTheDocument();
    fireEvent.click(row('Next').getByRole('button', { name: 'Start next' }));
    expect(h.onRunNow).toHaveBeenLastCalledWith('next');

    expect(row('Off').queryByRole('button', { name: /^Start/ })).toBeNull();
    expect(h.onRunNow).toHaveBeenCalledTimes(2);
  });

  it('shows the engine error as the waiting text when waiting for the engine', () => {
    renderQueue(
      snapshot([
        item('e1', {
          waitingReason: 'waiting_for_engine',
          job: makeJob({ id: 'e1', name: 'Engine Wait', error: 'qBittorrent offline' }),
        }),
      ]),
    );
    expect(screen.getByText('qBittorrent offline')).toBeInTheDocument();
  });

  it('reorders items within a lane and disables out-of-range moves', () => {
    const h = renderQueue(
      snapshot([
        item('a', { position: 1, job: makeJob({ id: 'a', name: 'Alpha' }) }),
        item('b', { position: 2, job: makeJob({ id: 'b', name: 'Beta' }) }),
        item('c', { position: 3, job: makeJob({ id: 'c', name: 'Gamma' }) }),
      ]),
    );
    expect(screen.getByLabelText('Move Alpha up')).toBeDisabled();
    expect(screen.getByLabelText('Move Gamma down')).toBeDisabled();

    fireEvent.click(screen.getByLabelText('Move Beta up'));
    expect(h.onReorder).toHaveBeenLastCalledWith('normal', ['b', 'a', 'c']);

    fireEvent.click(screen.getByLabelText('Move Beta down'));
    expect(h.onReorder).toHaveBeenLastCalledWith('normal', ['a', 'c', 'b']);

    // Disabled buttons do not fire handlers.
    fireEvent.click(screen.getByLabelText('Move Alpha up'));
    fireEvent.click(screen.getByLabelText('Move Gamma down'));
    expect(h.onReorder).toHaveBeenCalledTimes(2);
  });

  it('wires priority, pause/resume and cancel actions to the job id', () => {
    const h = renderQueue(
      snapshot([
        item('run', { job: makeJob({ id: 'run', name: 'Runner', status: 'queued' }) }),
        item('held', { job: makeJob({ id: 'held', name: 'Holder', status: 'paused' }) }),
      ]),
    );

    fireEvent.change(screen.getByLabelText('Priority for Runner'), { target: { value: 'high' } });
    expect(h.onSetPriority).toHaveBeenCalledWith('run', 'high');

    const runner = screen.getByTitle('Runner').closest('li')!;
    fireEvent.click(within(runner).getByRole('button', { name: /Pause/ }));
    expect(h.onPause).toHaveBeenCalledWith('run');
    expect(h.onResume).not.toHaveBeenCalled();

    const holder = screen.getByTitle('Holder').closest('li')!;
    fireEvent.click(within(holder).getByRole('button', { name: /Resume/ }));
    expect(h.onResume).toHaveBeenCalledWith('held');

    fireEvent.click(within(holder).getByRole('button', { name: /Cancel/ }));
    expect(h.onCancel).toHaveBeenCalledWith('held');
  });
});
