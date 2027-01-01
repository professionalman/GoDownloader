import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { Job, JobCapabilities, QueuedJob } from '../../types';
import * as api from '../../api';
import * as downloadUi from '../../downloadUi';
import { clearJobCapabilitiesCache } from '../../hooks/useJobCapabilities';
import { JobCard, type JobCardProps } from './JobCard';

vi.mock('../../api', async () => {
  const actual = await vi.importActual<typeof import('../../api')>('../../api');
  return { ...actual, getJobCapabilities: vi.fn() };
});

function makeJob(overrides: Partial<Job> = {}): Job {
  return {
    id: 'job-1',
    name: 'Sample',
    source: 'https://example.com/file.bin',
    type: 'download',
    engine: 'native_http',
    status: 'downloading',
    progress: 10,
    completedBytes: 10,
    totalBytes: 100,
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
  };
}

const card = (job: Partial<Job>, props: Partial<JobCardProps> = {}) => (
  <JobCard job={makeJob(job)} selected={false} {...props} />
);

beforeEach(() => {
  clearJobCapabilitiesCache();
  vi.mocked(api.getJobCapabilities).mockReset().mockReturnValue(new Promise<JobCapabilities>(() => {}));
});

afterEach(() => {
  vi.restoreAllMocks();
  vi.useRealTimers();
});

describe('what a card says', () => {
  it.each([
    [{ progress: 0, completedBytes: 0 }, 'Starting download…'],
    [{ progress: 0, completedBytes: 0, type: 'media' }, 'Starting video download…'],
    [{ status: 'processing' as const, type: 'media' }, 'Preparing the finished file…'],
  ])('%o: %s', (job, text) => {
    render(card(job));
    expect(screen.getByText(text)).toBeInTheDocument();
  });

  it.each(['downloading', 'processing', 'paused', 'seeding', 'analyzing', 'queued'] as const)(
    'shows once what a %s job is waiting for, as information',
    (status) => {
      render(card({ status, error: 'Saving the file to D:\\Films...' }));
      const message = screen.getByText('Saving the file to D:\\Films...');
      expect(message).toHaveClass('text-info');
      expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    },
  );

  it('shows how much of a waiting download is already there', () => {
    const { rerender } = render(card({ status: 'queued', progress: 60, completedBytes: 600, totalBytes: 1000 }));
    expect(screen.getByText('60.0%')).toBeInTheDocument();
    rerender(card({ status: 'queued', progress: 0, completedBytes: 0, totalBytes: 1000 }));
    expect(screen.queryByText('0.0%')).not.toBeInTheDocument();
  });

  it('shows why a job failed, with the button that helps', () => {
    const onOpenSettings = vi.fn();
    const error = 'INSUFFICIENT_DISK_SPACE: insufficient free space in C:\\x (free: 1073741824, required: 0, reserve: 0, remaining: 2147483648)';
    render(card({ status: 'failed', error }, { onOpenSettings }));
    expect(screen.getAllByRole('alert')).toHaveLength(1);
    expect(screen.getByRole('alert')).toHaveTextContent('Not enough free space on C:. 2.0 GiB needed, 1.0 GiB free.');
    fireEvent.click(screen.getByRole('button', { name: 'Open storage settings' }));
    expect(onOpenSettings).toHaveBeenCalledWith('storage');
  });

  it('offers a new link when the old one has expired', async () => {
    const error = 'The server refused access to the file (403). The link may have expired or may need a sign-in.';
    const onNewLink = vi.fn();
    const { rerender } = render(card({ status: 'failed', error }, { onNewLink }));
    await userEvent.click(screen.getByRole('button', { name: 'Use a new link' }));
    expect(onNewLink.mock.calls).toEqual([['job-1']]);

    rerender(card({ status: 'failed', error, engine: 'aria2' }, { onNewLink }));
    expect(screen.queryByRole('button', { name: 'Use a new link' })).not.toBeInTheDocument();
    rerender(card({ status: 'failed', error: 'The server reported an error (503).' }, { onNewLink }));
    expect(screen.queryByRole('button', { name: 'Use a new link' })).not.toBeInTheDocument();
  });

  it('offers to set up qBittorrent on a queued torrent that waits for it', () => {
    const onOpenSettings = vi.fn();
    const error = 'Waiting for qBittorrent: qBittorrent is not reachable at http://localhost:8081. GoDownloader retries automatically.';
    render(card({ status: 'queued', type: 'torrent', error }, { onOpenSettings }));
    expect(screen.getAllByText(error)).toHaveLength(1);
    fireEvent.click(screen.getByRole('button', { name: 'Set up qBittorrent' }));
    expect(onOpenSettings).toHaveBeenCalledWith('torrents');
  });

  it('names the category and never shows its id or the password of a link', () => {
    const job = { name: '', source: 'https://me:s3cret@example.com/a', categoryId: 'cat-77', conflictPolicy: 'fail' as const };
    const { container, rerender } = render(card(job, { categoryName: 'Films' }));
    fireEvent.click(screen.getByRole('button', { name: 'Show details' }));
    expect(screen.getByText('Films')).toBeInTheDocument();
    expect(screen.getByText('Fail if file exists')).toBeInTheDocument();
    expect(screen.getByText('https://example.com/a')).toBeInTheDocument();
    expect(container.innerHTML).not.toContain('s3cret');
    rerender(card(job));
    expect(container.innerHTML).not.toContain('cat-77');
  });

  it('explains a web page that was saved instead of a file', () => {
    render(card({ status: 'completed', source: 'https://site.example/watch/1', finalPath: 'D:\\1.html' }));
    expect(screen.getByText(/This link returned a web page, not a file\./)).toBeInTheDocument();
  });
});

describe('a download that waits', () => {
  const entry = (waitingReason?: string): QueuedJob => ({
    jobId: 'job-1', position: 1, action: 'start', enqueuedAt: '', updatedAt: '', waitingReason,
  });

  it('says when the download times begin and can start before', async () => {
    const begin = new Date(Date.now() + 60 * 60 * 1000);
    const onRunNow = vi.fn();
    render(
      card({ status: 'queued' }, { queueEntry: entry('waiting_for_hours'), hoursBeginAt: begin.toISOString(), onRunNow }),
    );
    expect(screen.getByText(`· Waits until ${downloadUi.formatClock(begin)}`)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Start now' }));
    await waitFor(() => expect(onRunNow).toHaveBeenCalledExactlyOnceWith('job-1'));
  });

  it.each(['waiting_for_slot', 'waiting_for_engine', undefined])('can start before the others: %s', async (reason) => {
    const onRunNow = vi.fn();
    render(card({ status: 'queued' }, { queueEntry: reason && entry(reason), onRunNow } as Partial<JobCardProps>));
    fireEvent.click(screen.getByRole('button', { name: 'Start next' }));
    await waitFor(() => expect(onRunNow).toHaveBeenCalledExactlyOnceWith('job-1'));
  });

  it.each(['analyzing', 'downloading', 'paused', 'completed', 'failed'] as const)(
    'is the only one with this button, not a %s one',
    (status) => {
      render(card({ status }, { onRunNow: vi.fn() }));
      expect(screen.queryByRole('button', { name: /^Start (now|next)$/ })).toBeNull();
    },
  );
});

describe('the finished file', () => {
  it.each(['completed', 'seeding'] as const)('is shown in its folder from a %s card', async (status) => {
    const onShowFile = vi.fn();
    render(card({ status }, { onShowFile, onOpenFolder: vi.fn(), onCancel: vi.fn(), onStopSeeding: vi.fn() }));
    fireEvent.click(screen.getByRole('button', { name: 'Show in folder' }));
    await waitFor(() => expect(onShowFile).toHaveBeenCalledWith('job-1'));
    fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
    // The default folder can be another one than the folder of this file.
    expect(screen.queryByText('Open downloads folder')).not.toBeInTheDocument();
    expect(screen.queryByRole('menuitem', { name: 'Cancel' })).not.toBeInTheDocument();
  });

  it('tells the user when the file is gone', async () => {
    const onShowFile = vi.fn().mockRejectedValue(new Error('The file is no longer in D:\\Films.'));
    render(card({ status: 'completed' }, { onShowFile }));
    const button = screen.getByRole('button', { name: 'Show in folder' });
    fireEvent.click(button);
    expect(await screen.findByRole('alert')).toHaveTextContent('The file is no longer in D:\\Films.');
    onShowFile.mockResolvedValue(undefined);
    fireEvent.click(button);
    await waitFor(() => expect(screen.queryByRole('alert')).not.toBeInTheDocument());
  });

  it('has only the button for the downloads folder in the browser version', async () => {
    const onOpenFolder = vi.fn();
    render(card({ status: 'completed' }, { onOpenFolder }));
    expect(screen.queryByRole('button', { name: 'Show in folder' })).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Open downloads folder' }));
    await waitFor(() => expect(onOpenFolder).toHaveBeenCalledTimes(1));
  });
});

describe('the menu', () => {
  it('works with the keyboard', async () => {
    const user = userEvent.setup();
    const onCancel = vi.fn();
    render(
      <>
        {card({}, { onCancel, onDelete: vi.fn() })}
        <button type="button">After</button>
      </>,
    );
    const trigger = screen.getByRole('button', { name: 'More actions' });
    trigger.focus();
    await user.keyboard('{Enter}');
    const item = (name: string) => within(screen.getByRole('menu')).getByRole('menuitem', { name });
    expect(item('Cancel')).toHaveFocus();
    await user.keyboard('{ArrowDown}'); // over Delete, which is not available
    expect(item('Copy source URL')).toHaveFocus();
    await user.keyboard('{ArrowDown}{ArrowDown}');
    expect(item('Cancel')).toHaveFocus();
    await user.keyboard('{ArrowUp}');
    expect(item('Show details')).toHaveFocus();
    await user.keyboard('{Home}{End}');
    expect(item('Show details')).toHaveFocus();

    await user.keyboard('{Escape}');
    expect(screen.queryByRole('menu')).not.toBeInTheDocument();
    expect(trigger).toHaveFocus();

    await user.keyboard('{Enter}{End}{Tab}');
    expect(screen.queryByRole('menu')).not.toBeInTheDocument();
    expect(trigger).not.toHaveFocus(); // Tab goes on to the next control

    trigger.focus();
    await user.keyboard('{Enter}{Enter}');
    await waitFor(() => expect(onCancel).toHaveBeenCalledWith('job-1'));
    expect(trigger).toHaveFocus();
  });

  it.each([
    ['a paused download', { status: 'paused' as const }, true],
    ['a failed download', { status: 'failed' as const }, true],
    ['a running download', { status: 'downloading' as const }, false],
    ['a waiting download', { status: 'queued' as const }, false],
    ['a download of aria2', { status: 'paused' as const, engine: 'aria2' }, false],
    ['a video', { status: 'failed' as const, type: 'media', engine: 'ytdlp' }, false],
    ['a torrent', { status: 'paused' as const, type: 'torrent', engine: 'torrent' }, false],
  ])('offers a new link for %s: %o %s', async (_, job, offered) => {
    const onNewLink = vi.fn();
    render(card(job, { onNewLink }));
    await userEvent.click(screen.getByRole('button', { name: 'More actions' }));
    const item = screen.queryByRole('menuitem', { name: 'Use a new link' });
    expect(item !== null).toBe(offered);
    if (!item) return;
    await userEvent.click(item);
    expect(onNewLink.mock.calls).toEqual([['job-1']]);
    expect(screen.queryByRole('menu')).not.toBeInTheDocument();
  });

  it('names the step before Delete', () => {
    render(card({ status: 'seeding', type: 'torrent' }, { onDelete: vi.fn() }));
    fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
    expect(screen.getByRole('menuitem', { name: /Delete/ })).toHaveTextContent('Stop seeding first');
  });
});

describe('the cost of a card', () => {
  it('asks for the capabilities of a finished job only when its details are open', () => {
    for (const status of ['completed', 'failed', 'cancelled'] as const) render(card({ id: status, status }));
    expect(api.getJobCapabilities).not.toHaveBeenCalled();
    fireEvent.click(screen.getAllByRole('button', { name: 'Show details' })[0]);
    expect(api.getJobCapabilities).toHaveBeenCalledExactlyOnceWith('completed');
    render(card({ id: 'running' }));
    expect(api.getJobCapabilities).toHaveBeenLastCalledWith('running');
  });

  it('does not ask again with every progress event, neither while waiting nor after a failure', async () => {
    vi.useFakeTimers();
    let fail!: (error: Error) => void;
    vi.mocked(api.getJobCapabilities).mockReturnValueOnce(new Promise((_, reject) => { fail = reject; }));
    const { rerender } = render(card({ updatedAt: 't0' }));
    rerender(card({ updatedAt: 't1' }));
    expect(api.getJobCapabilities).toHaveBeenCalledTimes(1);
    await act(async () => fail(new Error('busy')));

    vi.advanceTimersByTime(29_000);
    rerender(card({ updatedAt: 't2' }));
    expect(api.getJobCapabilities).toHaveBeenCalledTimes(1);
    vi.advanceTimersByTime(2_000);
    rerender(card({ updatedAt: 't3' }));
    expect(api.getJobCapabilities).toHaveBeenCalledTimes(2);
  });

  it('renders again only when something it shows has changed', () => {
    const rendered = vi.spyOn(downloadUi, 'engineLabel');
    const entry = (over: Partial<QueuedJob> = {}): QueuedJob => ({
      jobId: 'job-1', position: 2, action: 'start', enqueuedAt: 'a', updatedAt: 'b', waitingReason: 'waiting_for_slot', ...over,
    });
    const job = makeJob({ status: 'queued' });
    const props: JobCardProps = { job, selected: false, queueEntry: entry(), onCancel: vi.fn(), categoryName: 'A' };
    const { rerender } = render(<JobCard {...props} />);
    const count = () => rendered.mock.calls.length;

    const before = count();
    rerender(<JobCard {...props} queueEntry={entry({ updatedAt: 'later' })} />);
    expect(count()).toBe(before);

    const changes: Partial<JobCardProps>[] = [
      { queueEntry: entry({ position: 1 }) },
      { queueEntry: entry({ waitingReason: 'paused_by_user' }) },
      { job: { ...job } },
      { selected: true },
      { categoryName: 'B' },
      { onCancel: vi.fn() },
      { onShowFile: vi.fn() },
      { onRunNow: vi.fn() },
      { hoursBeginAt: '2027-01-04T23:00:00Z' },
    ];
    for (const change of changes) {
      rerender(<JobCard {...props} />);
      const last = count();
      rerender(<JobCard {...props} {...change} />);
      expect(count(), Object.keys(change)[0]).toBeGreaterThan(last);
    }
  });
});
