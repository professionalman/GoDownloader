import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { act, render, screen, fireEvent, waitFor, cleanup } from '@testing-library/react';
import type { ReactNode } from 'react';
import type { Job, QueueSnapshot, SyncSnapshot } from './types';
import * as api from './api';
import App from './App';

// ---------------------------------------------------------------------------
// Child components are replaced by stubs that expose their props, so these tests
// exercise App's own state wiring (event handling, rehydration, action handlers).
// ---------------------------------------------------------------------------
const props: Record<string, any> = {};

vi.mock('./components/AppShell', () => ({
  AppShell: (p: { children: ReactNode; connectionState: string; appVersion: string | null; downloadCount: number; queueCount: number; error?: string; onDismissError: () => void }) => {
    props.AppShell = p;
    return (
      <div>
        <span data-testid="conn">{p.connectionState}</span>
        <span data-testid="version">{p.appVersion ?? 'none'}</span>
        <span data-testid="count">{p.downloadCount}</span>
        <span data-testid="qcount">{p.queueCount}</span>
        {p.error && (
          <div role="alert">
            <span>{p.error}</span>
            <button aria-label="Dismiss error" onClick={p.onDismissError} />
          </div>
        )}
        {p.children}
      </div>
    );
  },
}));
vi.mock('./components/DownloadForm', () => ({
  DownloadForm: (p: { disabled: boolean }) => {
    props.DownloadForm = p;
    return <span data-testid="form-disabled">{String(p.disabled)}</span>;
  },
}));
vi.mock('./components/DownloadsPanel', () => ({
  DownloadsPanel: (p: { jobs: Job[]; initialLoading: boolean; selectedIds: Set<string> }) => {
    props.DownloadsPanel = p;
    return (
      <div data-testid="panel">
        <span data-testid="loading">{String(p.initialLoading)}</span>
        <span data-testid="selected">{[...p.selectedIds].sort().join(',')}</span>
        <ul>
          {p.jobs.map((j) => (
            <li key={j.id} data-testid={`job-${j.id}`}>
              {j.id}:{j.status}
            </li>
          ))}
        </ul>
      </div>
    );
  },
}));
vi.mock('./components/QueueSection', () => ({
  QueueSection: (p: unknown) => {
    props.QueueSection = p;
    return <div data-testid="queue-section" />;
  },
}));
vi.mock('./components/SettingsPanel', () => ({
  SettingsPanel: (p: { settings: unknown }) => {
    props.SettingsPanel = p;
    return <div data-testid="settings-panel">{JSON.stringify(p.settings)}</div>;
  },
}));
vi.mock('./components/FormatSelector', () => ({
  FormatSelector: (p: { job: Job }) => {
    props.FormatSelector = p;
    return <div data-testid="format-selector">{p.job.id}</div>;
  },
}));
vi.mock('./components/TorrentFileSelector', () => ({
  TorrentFileSelector: (p: { job: Job }) => {
    props.TorrentFileSelector = p;
    return <div data-testid="torrent-selector">{p.job.id}</div>;
  },
}));
vi.mock('./components/DeleteConfirmDialog', () => ({
  DeleteConfirmDialog: (p: { job: Job }) => {
    props.DeleteConfirmDialog = p;
    return <div data-testid="delete-dialog">{p.job.id}</div>;
  },
}));
vi.mock('./components/RecoveryBanner', async (orig) => {
  const actual = await orig<typeof import('./components/RecoveryBanner')>();
  return {
    ...actual,
    RecoveryBanner: (p: { onDismiss: () => void }) => {
      props.RecoveryBanner = p;
      return <div data-testid="recovery-banner" />;
    },
  };
});

vi.mock('./api', () => {
  const names = [
    'getJobs', 'getSyncSnapshot', 'getAppVersion', 'getRecoverySummary', 'createJob', 'createBatchJobs', 'bulkAction',
    'cancelJob', 'deleteJob', 'pauseJob', 'resumeJob', 'retryJob', 'replaceJobLink', 'getSettings', 'updateSettings', 'getQueueSnapshot',
    'reorderQueue', 'startTorrent', 'stopSeeding', 'openFolder', 'selectFormat', 'uploadTorrent', 'setJobPriority',
    'subscribeEvents', 'getCategories', 'hasDesktopFiles', 'pickFolder', 'showJobFile', 'hasAppUpdates',
    'getAppUpdateStatus', 'onFolderLink', 'hasShutdown', 'getShutdownPlan', 'setShutdownPlan', 'shutDownNow',
    'onShutdownPlanChanged',
  ];
  return Object.fromEntries(names.map((n) => [n, vi.fn()]));
});

const m = vi.mocked(api);

function job(id: string, status = 'queued', name = `name-${id}`): Job {
  return { id, name, status, type: 'direct', source: `https://e/${id}`, updatedAt: 't' } as unknown as Job;
}

function queue(queued = 0): QueueSnapshot {
  return { maxConcurrentDownloads: 3, runningDownloads: 0, queuedDownloads: queued, pausedDownloads: 0, items: [] } as QueueSnapshot;
}

function snapshot(jobs: Job[], cursor: number, q = queue()): SyncSnapshot {
  return { jobs, cursor, queue: q } as unknown as SyncSnapshot;
}

type SubOptions = Parameters<typeof api.subscribeEvents>[0];
let subs: Array<{ options: SubOptions; close: ReturnType<typeof vi.fn> }>;

function latestSub() {
  return subs[subs.length - 1];
}

async function renderApp() {
  render(<App />);
  await waitFor(() => expect(screen.getByTestId('loading').textContent).toBe('false'));
}

beforeEach(() => {
  for (const k of Object.keys(props)) delete props[k];
  vi.clearAllMocks();
  subs = [];
  m.subscribeEvents.mockImplementation((options: SubOptions) => {
    const entry = { options, close: vi.fn() };
    subs.push(entry);
    return { close: entry.close } as never;
  });
  m.getSyncSnapshot.mockResolvedValue(snapshot([job('a'), job('b')], 0, queue(2)));
  m.getJobs.mockResolvedValue([]);
  m.getAppVersion.mockResolvedValue('1.2.3');
  m.getSettings.mockResolvedValue({ maxConcurrentDownloads: 3 } as never);
  m.getRecoverySummary.mockResolvedValue({
    reconciledFinalizations: 0,
    reattachedTransfers: 0,
    restartedMetadataAcquisitions: 0,
    interruptedMediaJobs: 0,
    issues: [],
  } as never);
  m.getQueueSnapshot.mockResolvedValue(queue(5));
  m.getCategories.mockResolvedValue([]);
  m.hasDesktopFiles.mockReturnValue(false);
  m.hasAppUpdates.mockReturnValue(false);
  m.onFolderLink.mockReturnValue(() => {});
  m.hasShutdown.mockReturnValue(false);
  m.getShutdownPlan.mockResolvedValue(null);
  m.onShutdownPlanChanged.mockReturnValue(() => {});
  vi.spyOn(console, 'error').mockImplementation(() => {});
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

describe('App initial load', () => {
  it('renders snapshot jobs, queue count, version and subscribes from cursor 0', async () => {
    await renderApp();
    expect(screen.getByTestId('job-a')).toBeInTheDocument();
    expect(screen.getByTestId('job-b')).toBeInTheDocument();
    expect(screen.getByTestId('count').textContent).toBe('2');
    expect(screen.getByTestId('qcount').textContent).toBe('2');
    await waitFor(() => expect(screen.getByTestId('version').textContent).toBe('1.2.3'));
    expect(screen.getByTestId('conn').textContent).toBe('connecting');
    expect(subs.length).toBeGreaterThanOrEqual(1);
    expect(latestSub().options.getCursor!()).toBe(0);
    expect(screen.queryByTestId('recovery-banner')).toBeNull();
  });

  it('resubscribes from a positive snapshot cursor', async () => {
    m.getSyncSnapshot.mockResolvedValue(snapshot([job('a')], 40));
    await renderApp();
    await waitFor(() => expect(latestSub().options.getCursor!()).toBe(40));
    // The subscription that was replaced by the cursor resubscribe is closed.
    expect(subs.slice(0, -1).every((s) => s.close.mock.calls.length > 0)).toBe(true);
  });

  it('falls back to getJobs and says in plain words that the list could not be loaded', async () => {
    m.getSyncSnapshot.mockRejectedValue(new Error('snapshot unavailable'));
    m.getJobs.mockResolvedValue([job('z')]);
    await renderApp();
    expect(screen.getByRole('alert')).toHaveTextContent(
      'Your downloads could not be loaded. GoDownloader tries again by itself.',
    );
    await waitFor(() => expect(screen.getByTestId('job-z')).toBeInTheDocument());

    fireEvent.click(screen.getByLabelText('Dismiss error'));
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('never shows an empty list as long as the list could not be loaded', async () => {
    m.getSyncSnapshot.mockRejectedValue(new Error('down'));
    m.getJobs.mockRejectedValue(new Error('also down'));
    render(<App />);
    expect(await screen.findByRole('alert')).toHaveTextContent('could not be loaded');
    expect(screen.getByTestId('loading').textContent).toBe('true');
    fireEvent.click(screen.getByLabelText('Dismiss error'));
    expect(screen.getByTestId('loading').textContent).toBe('true');

    m.getSyncSnapshot.mockResolvedValue(snapshot([], 5));
    await waitFor(() => expect(screen.getByTestId('loading').textContent).toBe('false'), { timeout: 5_000 });
  });

  it('shows the recovery banner when interventions exist and hides it on dismiss', async () => {
    m.getRecoverySummary.mockResolvedValue({
      reconciledFinalizations: 1,
      reattachedTransfers: 0,
      restartedMetadataAcquisitions: 0,
      interruptedMediaJobs: 0,
      issues: [],
    } as never);
    await renderApp();
    await waitFor(() => expect(screen.getByTestId('recovery-banner')).toBeInTheDocument());
    act(() => props.RecoveryBanner.onDismiss());
    expect(screen.queryByTestId('recovery-banner')).toBeNull();
  });

  it('logs a warning when the recovery summary fails and keeps settings/version errors silent', async () => {
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => {});
    m.getRecoverySummary.mockRejectedValue(new Error('no summary'));
    m.getSettings.mockRejectedValue(new Error('no settings'));
    m.getAppVersion.mockRejectedValue(new Error('no version'));
    await renderApp();
    await waitFor(() => expect(warn).toHaveBeenCalledWith('Failed to fetch recovery summary:', expect.any(Error)));
    expect(screen.getByTestId('version').textContent).toBe('none');
    expect(screen.queryByRole('alert')).toBeNull();
    warn.mockRestore();
  });
});

describe('App live events', () => {
  it('upserts, deduplicates by sequence, deletes, and refreshes the queue', async () => {
    await renderApp();
    const { onEvent } = latestSub().options;

    act(() => onEvent('job.updated', job('a', 'downloading'), 5));
    expect(screen.getByTestId('job-a').textContent).toBe('a:downloading');
    await waitFor(() => expect(screen.getByTestId('qcount').textContent).toBe('5'));

    // Older/equal sequence is ignored.
    act(() => onEvent('job.updated', job('a', 'paused'), 5));
    expect(screen.getByTestId('job-a').textContent).toBe('a:downloading');

    // Ephemeral (no sequence) events always apply.
    act(() => onEvent('job.created', job('c', 'queued')));
    expect(screen.getByTestId('job-c')).toBeInTheDocument();

    act(() => onEvent('job.deleted', job('b'), 6));
    expect(screen.queryByTestId('job-b')).toBeNull();
    expect(latestSub().options.getCursor!()).toBe(6);
  });

  it('marks the connection connected on open', async () => {
    await renderApp();
    act(() => latestSub().options.onConnected!());
    expect(screen.getByTestId('conn').textContent).toBe('connected');
  });

  it('rehydrates from a fresh snapshot on sync.required and resubscribes from its cursor', async () => {
    await renderApp();
    const first = latestSub();
    m.getSyncSnapshot.mockResolvedValue(snapshot([job('a', 'completed')], 90, queue(7)));
    await act(async () => {
      await first.options.onSyncRequired!({ cursor: 0, reason: 'event_gap' });
    });
    expect(first.close).toHaveBeenCalled();
    expect(screen.getByTestId('job-a').textContent).toBe('a:completed');
    expect(screen.queryByTestId('job-b')).toBeNull();
    expect(screen.getByTestId('qcount').textContent).toBe('7');
    await waitFor(() => expect(latestSub()).not.toBe(first));
    expect(latestSub().options.getCursor!()).toBe(90);
  });

  it('stream errors switch to reconnecting and trigger rehydration', async () => {
    await renderApp();
    const sub = latestSub();
    sub.close.mockImplementation(() => {
      throw new Error('close failed');
    });
    m.getSyncSnapshot.mockClear();
    m.getSyncSnapshot.mockResolvedValue(snapshot([job('a')], 3));
    act(() => sub.options.onError!());
    expect(screen.getByTestId('conn').textContent).toBe('reconnecting');
    await waitFor(() => expect(m.getSyncSnapshot).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(latestSub().options.getCursor!()).toBe(3));
  });

  it('ignores a superseded rehydration and logs a failed one', async () => {
    await renderApp();
    const { onSyncRequired } = latestSub().options;

    let resolveFirst!: (s: SyncSnapshot) => void;
    m.getSyncSnapshot
      .mockImplementationOnce(() => new Promise((r) => { resolveFirst = r; }))
      .mockResolvedValueOnce(snapshot([job('new')], 10));
    let p1!: Promise<void>;
    await act(async () => {
      p1 = onSyncRequired!({ cursor: 0, reason: 'x' }) as unknown as Promise<void>;
      await onSyncRequired!({ cursor: 0, reason: 'y' });
    });
    await act(async () => {
      resolveFirst(snapshot([job('stale')], 5));
      await p1;
    });
    expect(screen.getByTestId('job-new')).toBeInTheDocument();
    expect(screen.queryByTestId('job-stale')).toBeNull();

    m.getSyncSnapshot.mockRejectedValueOnce(new Error('rehydrate failed'));
    vi.useFakeTimers();
    await act(async () => {
      await latestSub().options.onSyncRequired!({ cursor: 0, reason: 'z' });
      await vi.advanceTimersByTimeAsync(5_000);
    });
    expect(console.error).toHaveBeenCalledWith('Failed to rehydrate state from sync snapshot:', expect.any(Error));
  });
});

describe('App download submission', () => {
  it('creates a single job, disabling the form while submitting', async () => {
    let resolve!: (j: Job) => void;
    m.createJob.mockImplementation(() => new Promise((r) => { resolve = r; }));
    await renderApp();
    let p!: Promise<void>;
    act(() => {
      p = props.DownloadForm.onSubmit(['https://e/x'], 'high', 'c', 'd', 'rename', undefined, undefined, ['t'], undefined, 'aria2');
    });
    expect(screen.getByTestId('form-disabled').textContent).toBe('true');
    await act(async () => {
      resolve(job('x'));
      await p;
    });
    expect(m.createJob).toHaveBeenCalledWith('https://e/x', 'high', 'c', 'd', 'rename', undefined, undefined, ['t'], 'aria2');
    expect(screen.getByTestId('job-x')).toBeInTheDocument();
    expect(screen.getByTestId('form-disabled').textContent).toBe('false');
    await waitFor(() => expect(m.getQueueSnapshot).toHaveBeenCalled());
  });

  it('sends the names and folders of the files of a shared folder, also for a single file', async () => {
    m.createBatchJobs.mockResolvedValue({ items: [{ index: 0, job: job('p') }] } as never);
    await renderApp();
    const files = [{ name: 'a.mp4', folder: 'Course/Week 1', source: 's1' }];
    await act(async () => {
      await props.DownloadForm.onSubmit(['s1'], 'normal', undefined, 'D:\\x', undefined, undefined, undefined, undefined, files);
    });
    expect(m.createJob).not.toHaveBeenCalled();
    expect(m.createBatchJobs).toHaveBeenCalledWith([
      expect.objectContaining({ source: 's1', name: 'a.mp4', subfolder: 'Course/Week 1', destinationDir: 'D:\\x' }),
    ]);
  });

  it('creates a batch and keeps only items that produced a job', async () => {
    m.createBatchJobs.mockResolvedValue({
      items: [{ index: 0, job: job('p') }, { index: 1, error: { message: 'bad' } }, { index: 2, job: job('q') }],
    } as never);
    await renderApp();
    let result: unknown;
    await act(async () => {
      result = await props.DownloadForm.onSubmit(['s1', 's2', 's3'], 'normal', undefined, undefined, undefined, undefined, undefined, undefined, undefined, 'aria2');
    });
    expect(result).toEqual({ failures: [{ index: 1, source: 's2', message: 'bad' }] });
    expect(m.createBatchJobs).toHaveBeenCalledWith([
      expect.objectContaining({ source: 's1', priority: 'normal', engine: 'aria2' }),
      expect.objectContaining({ source: 's2' }),
      expect.objectContaining({ source: 's3', engine: 'aria2' }),
    ]);
    expect(screen.getByTestId('job-p')).toBeInTheDocument();
    expect(screen.getByTestId('job-q')).toBeInTheDocument();
  });

  it.each([
    { label: 'Error', thrown: new Error('quota exceeded'), message: 'quota exceeded' },
    { label: 'non-Error', thrown: 'weird', message: 'The download could not be added. Try again.' },
  ])('gives a $label from job creation back to the form and leaves the error bar empty', async ({ thrown, message }) => {
    m.createJob.mockRejectedValue(thrown);
    await renderApp();
    let caught: unknown;
    await act(async () => {
      await props.DownloadForm.onSubmit(['s'], 'normal').catch((e: unknown) => { caught = e; });
    });
    expect((caught as Error).message).toBe(message);
    expect(screen.queryByRole('alert')).toBeNull();
    expect(screen.getByTestId('form-disabled').textContent).toBe('false');
  });

  it('uploads a torrent and gives upload failures back to the form', async () => {
    const file = new File(['x'], 'a.torrent');
    m.uploadTorrent.mockResolvedValueOnce(job('t1'));
    await renderApp();
    await act(async () => {
      await props.DownloadForm.onUploadTorrent(file, 'low', 'c', 'd', undefined, undefined, ['u']);
    });
    expect(m.uploadTorrent).toHaveBeenCalledWith(file, 'low', 'c', 'd', undefined, undefined, ['u']);
    expect(screen.getByTestId('job-t1')).toBeInTheDocument();

    m.uploadTorrent.mockRejectedValueOnce(42);
    let caught: unknown;
    await act(async () => {
      await props.DownloadForm.onUploadTorrent(file, 'low').catch((e: unknown) => { caught = e; });
    });
    expect((caught as Error).message).toBe('The torrent file could not be added. Try again.');
    expect(screen.queryByRole('alert')).toBeNull();
  });
});

describe('App job actions', () => {
  type ActionCase = {
    name: string;
    prop: string;
    api: keyof typeof m;
    fallback: string;
    from?: 'DownloadsPanel' | 'QueueSection';
  };
  const actions: ActionCase[] = [
    { name: 'cancel', prop: 'onCancel', api: 'cancelJob', fallback: 'The download could not be cancelled. Try again.' },
    { name: 'pause', prop: 'onPause', api: 'pauseJob', fallback: 'The download could not be paused. Try again.' },
    { name: 'resume', prop: 'onResume', api: 'resumeJob', fallback: 'The download could not be resumed. Try again.' },
    { name: 'retry', prop: 'onRetry', api: 'retryJob', fallback: 'The download could not be started again. Try again.' },
    { name: 'stop seeding', prop: 'onStopSeeding', api: 'stopSeeding', fallback: 'Seeding could not be stopped. Try again.' },
  ];

  it.each(actions)('$name applies the updated job', async ({ prop, api: fn }) => {
    (m[fn] as any).mockResolvedValue(job('a', 'paused'));
    await renderApp();
    m.getQueueSnapshot.mockClear();
    await act(async () => {
      await props.DownloadsPanel[prop]('a');
    });
    expect(m[fn]).toHaveBeenCalledWith('a');
    expect(screen.getByTestId('job-a').textContent).toBe('a:paused');
    await waitFor(() => expect(m.getQueueSnapshot).toHaveBeenCalledTimes(1));
  });

  it.each(actions)('$name surfaces Error messages and falls back for non-Errors', async ({ prop, api: fn, fallback }) => {
    await renderApp();
    (m[fn] as any).mockRejectedValueOnce(new Error(`${prop} broke`));
    await act(async () => {
      await props.DownloadsPanel[prop]('a');
    });
    expect(screen.getByRole('alert')).toHaveTextContent(`${prop} broke`);
    (m[fn] as any).mockRejectedValueOnce({});
    await act(async () => {
      await props.DownloadsPanel[prop]('a');
    });
    expect(screen.getByRole('alert')).toHaveTextContent(fallback);
  });

  it.each(['DownloadsPanel', 'QueueSection'])('starts a waiting download from %s and reloads the queue at once', async (place) => {
    m.bulkAction.mockResolvedValue({ results: [{ jobId: 'a', success: true, job: job('a', 'downloading') }] } as never);
    await renderApp();
    if (place === 'QueueSection') act(() => props.AppShell.onViewModeChange('queue'));
    m.getQueueSnapshot.mockClear();
    await act(async () => {
      await props[place].onRunNow('a');
    });
    expect(m.bulkAction).toHaveBeenCalledExactlyOnceWith('run_now', ['a']);
    expect(m.getQueueSnapshot).toHaveBeenCalledTimes(1);
    act(() => props.AppShell.onViewModeChange('downloads'));
    expect(screen.getByTestId('job-a').textContent).toBe('a:downloading');
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('says why a waiting download cannot start', async () => {
    await renderApp();
    const fallback = 'The download could not be started. Try again.';
    const failures: [() => unknown, string][] = [
      [() => m.bulkAction.mockRejectedValueOnce(new Error('No answer.')), 'No answer.'],
      [() => m.bulkAction.mockResolvedValueOnce(results(['a'], ['a'])), 'The file is in use.'],
      [() => m.bulkAction.mockResolvedValueOnce({ results: [{ jobId: 'a', success: false }] } as never), fallback],
      [() => m.bulkAction.mockResolvedValueOnce({ results: [] } as never), fallback],
    ];
    for (const [fail, message] of failures) {
      fail();
      await act(async () => {
        await props.DownloadsPanel.onRunNow('a');
      });
      expect(screen.getByRole('alert')).toHaveTextContent(message);
    }
  });

  it('updates a job in place via onJobUpdated and says when the folder cannot be opened', async () => {
    await renderApp();
    act(() => props.DownloadsPanel.onJobUpdated(job('b', 'failed')));
    expect(screen.getByTestId('job-b').textContent).toBe('b:failed');
    m.openFolder.mockRejectedValueOnce(new Error('The folder is gone.'));
    await act(async () => {
      await props.DownloadsPanel.onOpenFolder();
    });
    expect(screen.getByRole('alert')).toHaveTextContent('The folder is gone.');
  });

  it('opens the delete dialog, deletes the job, and rethrows delete failures', async () => {
    m.deleteJob.mockResolvedValueOnce(undefined);
    await renderApp();
    act(() => props.DownloadsPanel.onDelete('a'));
    expect(screen.getByTestId('delete-dialog').textContent).toBe('a');
    await act(async () => {
      await props.DeleteConfirmDialog.onConfirm('a', true);
    });
    expect(m.deleteJob).toHaveBeenCalledWith('a', true);
    expect(screen.queryByTestId('job-a')).toBeNull();
    expect(screen.queryByTestId('delete-dialog')).toBeNull();

    act(() => props.DownloadsPanel.onDelete('b'));
    act(() => props.DeleteConfirmDialog.onClose());
    expect(screen.queryByTestId('delete-dialog')).toBeNull();

    act(() => props.DownloadsPanel.onDelete('b'));
    for (const thrown of [new Error('locked'), 'x']) {
      m.deleteJob.mockRejectedValueOnce(thrown);
      let caught: unknown;
      await act(async () => {
        await props.DeleteConfirmDialog.onConfirm('b', false).catch((e: unknown) => { caught = e; });
      });
      expect(caught).toBe(thrown);
      // The dialog is still open and shows the problem itself.
      expect(screen.queryByRole('alert')).toBeNull();
    }
    expect(screen.getByTestId('job-b')).toBeInTheDocument();
  });

  it('gives a download a new link, and closes the dialog when the download goes on without one', async () => {
    const failed = { ...job('a', 'failed'), type: 'download', engine: 'native_http', updatedAt: '2027-01-02T10:00:00Z' };
    m.getSyncSnapshot.mockResolvedValue(snapshot([failed, { ...failed, id: 'b', engine: 'aria2' }], 0));
    await renderApp();
    const dialog = () => screen.queryByRole('dialog', { name: 'Use a new link' });

    act(() => props.DownloadsPanel.onNewLink('b')); // aria2 cannot do it
    expect(dialog()).toBeNull();

    act(() => props.DownloadsPanel.onNewLink('a'));
    m.replaceJobLink.mockRejectedValueOnce(new Error('The link is not valid. Check it and try again.'));
    m.replaceJobLink.mockResolvedValueOnce({ ...failed, status: 'queued', updatedAt: '2027-01-02T10:00:01Z' });
    fireEvent.change(screen.getByRole('textbox', { name: 'New link' }), { target: { value: 'https://e/new' } });
    fireEvent.click(screen.getByRole('button', { name: 'Continue download' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('The link is not valid. Check it and try again.');
    fireEvent.click(screen.getByRole('button', { name: 'Continue download' }));
    await waitFor(() => expect(dialog()).toBeNull());
    expect(m.replaceJobLink.mock.calls).toEqual([['a', 'https://e/new'], ['a', 'https://e/new']]);
    expect(screen.getByTestId('job-a')).toHaveTextContent('a:queued');

    const event = (status: string, second: number) =>
      act(() => latestSub().options.onEvent('job.updated', { ...failed, status, updatedAt: `2027-01-02T10:00:0${second}Z` } as Job, second));
    event('failed', 2);
    act(() => props.DownloadsPanel.onNewLink('a'));
    expect(dialog()).not.toBeNull();
    event('downloading', 3);
    await waitFor(() => expect(dialog()).toBeNull());
    event('failed', 4);
    expect(screen.getByTestId('job-a')).toHaveTextContent('a:failed');
    expect(dialog()).toBeNull();
  });

  it('selects a format through the format selector and handles failures', async () => {
    m.selectFormat.mockResolvedValueOnce(job('a', 'queued'));
    await renderApp();
    act(() => props.DownloadsPanel.onSelectFormat('a'));
    expect(screen.getByTestId('format-selector').textContent).toBe('a');
    await act(async () => {
      await props.FormatSelector.onSelect('a', 'f22', { languages: ['en'] });
    });
    expect(m.selectFormat).toHaveBeenCalledWith('a', 'f22', { languages: ['en'] });
    expect(screen.queryByTestId('format-selector')).toBeNull();

    act(() => props.DownloadsPanel.onSelectFormat('a'));
    act(() => props.FormatSelector.onClose());
    expect(screen.queryByTestId('format-selector')).toBeNull();

    act(() => props.DownloadsPanel.onSelectFormat('a'));
    for (const thrown of [new Error('format gone'), null]) {
      m.selectFormat.mockRejectedValueOnce(thrown);
      let caught: unknown = 'unset';
      await act(async () => {
        await props.FormatSelector.onSelect('a', 'f1').catch((e: unknown) => { caught = e; });
      });
      expect(caught).toBe(thrown);
      // The dialog is still open and shows the problem itself.
      expect(screen.queryByRole('alert')).toBeNull();
    }
    expect(screen.getByTestId('format-selector')).toBeInTheDocument();
  });

  it('starts a torrent through the file selector and closes it', async () => {
    m.startTorrent.mockResolvedValue(job('b', 'downloading'));
    await renderApp();
    act(() => props.DownloadsPanel.onSelectTorrentFiles('b'));
    expect(screen.getByTestId('torrent-selector').textContent).toBe('b');
    const files = [{ index: 0, selected: true }];
    const policy = { mode: 'none' };
    await act(async () => {
      await props.TorrentFileSelector.onStart('b', files, policy);
    });
    expect(m.startTorrent).toHaveBeenCalledWith('b', files, policy);
    expect(screen.getByTestId('job-b').textContent).toBe('b:downloading');
    expect(screen.queryByTestId('torrent-selector')).toBeNull();

    act(() => props.DownloadsPanel.onSelectTorrentFiles('b'));
    act(() => props.TorrentFileSelector.onClose());
    expect(screen.queryByTestId('torrent-selector')).toBeNull();
  });

  it('does not open selectors for unknown job ids', async () => {
    await renderApp();
    act(() => {
      props.DownloadsPanel.onSelectFormat('ghost');
      props.DownloadsPanel.onSelectTorrentFiles('ghost');
      props.DownloadsPanel.onDelete('ghost');
    });
    expect(screen.queryByTestId('format-selector')).toBeNull();
    expect(screen.queryByTestId('torrent-selector')).toBeNull();
    expect(screen.queryByTestId('delete-dialog')).toBeNull();
  });
});

describe('App bulk actions', () => {
  it('ignores an empty selection', async () => {
    await renderApp();
    await act(async () => {
      await props.DownloadsPanel.onBulkAction('pause', []);
    });
    expect(m.bulkAction).not.toHaveBeenCalled();
  });

  it('applies results, deselects succeeded ids, and clears the error on full success', async () => {
    await renderApp();
    act(() => props.DownloadsPanel.onSelectVisible(['a', 'b']));
    expect(screen.getByTestId('selected').textContent).toBe('a,b');
    m.bulkAction.mockResolvedValue({
      succeeded: 2,
      failed: 0,
      results: [
        { jobId: 'a', success: true, job: job('a', 'paused') },
        { jobId: 'b', success: true },
      ],
    } as never);
    await act(async () => {
      await props.DownloadsPanel.onBulkAction('pause', ['a', 'b']);
    });
    expect(m.bulkAction).toHaveBeenCalledWith('pause', ['a', 'b']);
    expect(screen.getByTestId('job-a').textContent).toBe('a:paused');
    expect(screen.getByTestId('selected').textContent).toBe('');
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('reports per-job failures using job names, ids and a default message', async () => {
    await renderApp();
    act(() => props.DownloadsPanel.onSelectVisible(['a', 'b']));
    m.bulkAction.mockResolvedValue({
      succeeded: 1,
      failed: 2,
      results: [
        { jobId: 'b', success: true },
        { jobId: 'a', success: false, error: { code: 'X', message: 'not pausable' } },
        { jobId: 'ghost', success: false },
      ],
    } as never);
    await act(async () => {
      await props.DownloadsPanel.onBulkAction('pause', ['a', 'b', 'ghost']);
    });
    expect(screen.getByRole('alert').textContent).toBe(
      '2 of 3 downloads could not be paused.\nname-a: not pausable\nA download that is no longer in the list: Try again.',
    );
    expect(screen.getByTestId('selected').textContent).toBe('a');
  });

  it.each([
    { thrown: new Error('bulk broke'), msg: 'The download could not be started again. name-a: bulk broke' },
    { thrown: 'nope', msg: 'name-a: GoDownloader did not answer. Try again.' },
  ])('surfaces a thrown bulk error ($msg)', async ({ thrown, msg }) => {
    m.bulkAction.mockRejectedValue(thrown);
    await renderApp();
    await act(async () => {
      await props.DownloadsPanel.onBulkAction('retry', ['a']);
    });
    expect(screen.getByRole('alert')).toHaveTextContent(msg);
  });

  it('clears the selection and supports toggling and deselecting', async () => {
    await renderApp();
    act(() => props.DownloadsPanel.onToggleSelect('a'));
    act(() => props.DownloadsPanel.onToggleSelect('b'));
    expect(screen.getByTestId('selected').textContent).toBe('a,b');
    act(() => props.DownloadsPanel.onDeselectVisible(['a']));
    expect(screen.getByTestId('selected').textContent).toBe('b');
    act(() => props.DownloadsPanel.onClearSelection());
    expect(screen.getByTestId('selected').textContent).toBe('');
  });
});

describe('App queue view and settings', () => {
  it('switches to the queue view and wires priority and reorder handlers', async () => {
    await renderApp();
    act(() => props.AppShell.onViewModeChange('queue'));
    expect(screen.getByTestId('queue-section')).toBeInTheDocument();
    expect(props.DownloadsPanel.hidden).toBe(true);

    m.setJobPriority.mockResolvedValueOnce(job('a', 'queued', 'renamed'));
    await act(async () => {
      await props.QueueSection.onSetPriority('a', 'high');
    });
    expect(m.setJobPriority).toHaveBeenCalledWith('a', 'high');

    m.reorderQueue.mockResolvedValueOnce(undefined);
    m.getQueueSnapshot.mockClear();
    await act(async () => {
      await props.QueueSection.onReorder('high', ['b', 'a']);
    });
    expect(m.reorderQueue).toHaveBeenCalledWith('high', ['b', 'a']);
    // At once, without the pause that merges events: the next click on an arrow starts from the new order.
    expect(m.getQueueSnapshot).toHaveBeenCalledTimes(1);

    m.setJobPriority.mockRejectedValueOnce(new Error('priority locked'));
    await act(async () => {
      await props.QueueSection.onSetPriority('a', 'low');
    });
    expect(screen.getByTestId('queue-section')).toBeInTheDocument();
    expect(screen.getByRole('alert')).toHaveTextContent('priority locked');

    for (const [call, msg] of [
      [() => { m.setJobPriority.mockRejectedValueOnce(1); return props.QueueSection.onSetPriority('a', 'low'); }, 'The priority could not be changed. Try again.'],
      [() => { m.reorderQueue.mockRejectedValueOnce(new Error('reorder broke')); return props.QueueSection.onReorder('low', []); }, 'reorder broke'],
      [() => { m.reorderQueue.mockRejectedValueOnce(1); return props.QueueSection.onReorder('low', []); }, 'The order could not be changed. Try again.'],
    ] as const) {
      await act(async () => {
        await call();
      });
      expect(screen.getByRole('alert')).toHaveTextContent(msg);
    }
  });

  it('opens settings, saves through updateSettings, and closes', async () => {
    m.updateSettings.mockResolvedValue({ maxConcurrentDownloads: 9 } as never);
    await renderApp();
    await waitFor(() => expect(m.getSettings).toHaveBeenCalled());
    act(() => props.AppShell.onOpenSettings());
    await waitFor(() => expect(screen.getByTestId('settings-panel').textContent).toContain('"maxConcurrentDownloads":3'));
    await act(async () => {
      await props.SettingsPanel.onSave({ maxConcurrentDownloads: 9 });
    });
    expect(m.updateSettings).toHaveBeenCalledWith({ maxConcurrentDownloads: 9 });
    expect(screen.getByTestId('settings-panel').textContent).toContain('"maxConcurrentDownloads":9');
    act(() => props.SettingsPanel.onClose());
    expect(screen.queryByTestId('settings-panel')).toBeNull();
  });

  it('keeps the previous queue when a queue refresh fails', async () => {
    m.getQueueSnapshot.mockRejectedValue(new Error('queue down'));
    m.pauseJob.mockResolvedValue(job('a', 'paused'));
    await renderApp();
    await act(async () => {
      await props.DownloadsPanel.onPause('a');
    });
    expect(screen.getByTestId('qcount').textContent).toBe('2');
    expect(screen.queryByRole('alert')).toBeNull();
  });

  it('closes the live subscription on unmount', async () => {
    const { unmount } = render(<App />);
    await waitFor(() => expect(screen.getByTestId('loading').textContent).toBe('false'));
    const sub = latestSub();
    unmount();
    expect(sub.close).toHaveBeenCalled();
  });
});

function withData(id: string, status: string, completedBytes: number, type = 'direct'): Job {
  return { ...job(id, status), type, completedBytes } as Job;
}

function results(ids: string[], failing: string[] = []) {
  return {
    results: ids.map((id) =>
      failing.includes(id)
        ? { jobId: id, success: false, error: { code: 'BUSY', message: 'The file is in use.' } }
        : { jobId: id, success: true },
    ),
  } as never;
}

describe('App: many links at once', () => {
  const links = Array.from({ length: 250 }, (_, i) => `https://e/${i}`);

  it('sends groups of 100, goes on after a failed group and returns the place of every failed link', async () => {
    m.createBatchJobs
      .mockResolvedValueOnce({ items: [{ index: 3, error: { code: 'X', message: 'Not a link.' } }, { index: 4, job: job('n4') }] } as never)
      .mockRejectedValueOnce(new Error('No answer.'))
      .mockResolvedValueOnce({ items: [{ index: 49, error: { code: 'X', message: 'Not a link.' } }] } as never);
    await renderApp();
    let result!: { failures: { index: number; source: string; message: string }[] };
    await act(async () => {
      result = await props.DownloadForm.onSubmit(links, 'normal');
    });
    expect(m.createBatchJobs.mock.calls.map(([inputs]) => inputs.length)).toEqual([100, 100, 50]);
    expect(result.failures).toHaveLength(102);
    expect(result.failures[0]).toEqual({ index: 3, source: links[3], message: 'Not a link.' });
    expect(result.failures[1]).toEqual({ index: 100, source: links[100], message: 'No answer.' });
    expect(result.failures[101]).toEqual({ index: 249, source: links[249], message: 'Not a link.' });
    expect(result.failures.every((failure) => failure.source === links[failure.index])).toBe(true);
    expect(screen.getByTestId('job-n4')).toBeInTheDocument();
  });

  it('fails as a whole only when nothing could be sent', async () => {
    m.createBatchJobs.mockRejectedValue(new Error('No answer.'));
    await renderApp();
    let caught: unknown;
    await act(async () => {
      await props.DownloadForm.onSubmit(links, 'normal').catch((err: unknown) => { caught = err; });
    });
    expect(m.createBatchJobs).toHaveBeenCalledTimes(3);
    expect((caught as Error).message).toBe('No answer.');
  });
});

describe('App: clearing finished downloads', () => {
  const finished = Array.from({ length: 250 }, (_, i) => job(`f${i}`, i % 5 === 0 ? 'cancelled' : 'completed'));

  beforeEach(() => {
    m.getSyncSnapshot.mockResolvedValue(snapshot([job('run', 'downloading'), job('bad', 'failed'), ...finished], 5));
  });

  it('asks first, removes in groups of 100 and lists what could not be removed', async () => {
    const stuck = ['f7', ...finished.slice(200, 211).map((entry) => entry.id)];
    m.bulkAction.mockImplementation(async (_action, ids) => results(ids, stuck));
    await renderApp();
    act(() => props.DownloadsPanel.onClearFinished());
    const dialog = screen.getByRole('alertdialog', { name: 'Remove 250 finished and cancelled downloads from the list?' });
    expect(dialog).toHaveTextContent('The downloaded files stay on your disk.');
    expect(m.bulkAction).not.toHaveBeenCalled();

    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Remove from list' }));
    });
    expect(m.bulkAction.mock.calls.map(([action, ids]) => [action, ids.length])).toEqual([['delete', 100], ['delete', 100], ['delete', 50]]);
    expect(m.bulkAction.mock.calls.flatMap(([, ids]) => ids)).toEqual(finished.map((entry) => entry.id));
    // The running and the failed download stay, and so do those that could not be removed.
    expect(screen.getByTestId('count').textContent).toBe('14');
    expect(screen.getByTestId('job-run')).toBeInTheDocument();
    expect(screen.getByTestId('job-bad')).toBeInTheDocument();

    const lines = screen.getByRole('alert').textContent!.split('\n');
    expect(lines[0]).toBe('12 of 250 downloads could not be removed from the list.');
    expect(lines[1]).toBe('name-f7: The file is in use.');
    expect(lines).toHaveLength(12);
    expect(lines[11]).toBe('and 2 more');
  });

  it('goes on with the next group when one is not answered, and events for removed downloads change nothing', async () => {
    m.bulkAction
      .mockRejectedValueOnce(new Error('No answer.'))
      .mockImplementation(async (_action, ids) => results(ids));
    await renderApp();
    await waitFor(() => expect(latestSub().options.getCursor!()).toBe(5));
    act(() => props.DownloadsPanel.onClearFinished());
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Remove from list' }));
    });
    expect(m.bulkAction).toHaveBeenCalledTimes(3);
    expect(screen.getByTestId('count').textContent).toBe('102');
    expect(screen.getByRole('alert')).toHaveTextContent('100 of 250 downloads could not be removed from the list.');
    act(() => latestSub().options.onEvent('job.deleted', job('f249'), 6));
    expect(screen.getByTestId('count').textContent).toBe('102');
  });

  it('asks before selected downloads leave the list, and does nothing when the user keeps them', async () => {
    await renderApp();
    await act(async () => {
      await props.DownloadsPanel.onBulkAction('delete', ['bad']);
    });
    expect(screen.getByRole('alertdialog', { name: 'Remove 1 download from the list?' })).toHaveTextContent(
      'What this download has already loaded will be deleted.',
    );
    fireEvent.keyDown(window, { key: 'Escape' });
    expect(screen.queryByRole('alertdialog')).toBeNull();
    expect(m.bulkAction).not.toHaveBeenCalled();
  });
});

describe('App: what a removal says about the files', () => {
  it.each([
    [['done', 'stopped', 'badTorrent'], 'The downloaded files stay on your disk.'],
    [['done', 'bad'], 'Finished files stay on your disk. What failed downloads have already loaded will be deleted.'],
    [['badTorrent', 'bad'], 'Finished files and files of torrents stay on your disk. What failed downloads have already loaded will be deleted.'],
  ])('for %s', async (ids, text) => {
    m.getSyncSnapshot.mockResolvedValue(
      snapshot([job('done', 'completed'), job('stopped', 'cancelled'), job('bad', 'failed'), withData('badTorrent', 'failed', 1024, 'torrent')], 5),
    );
    await renderApp();
    await act(async () => { await props.DownloadsPanel.onBulkAction('delete', ids); });
    expect(screen.getByRole('alertdialog')).toHaveTextContent(text);
  });
});

describe('App: cancelling', () => {
  const open = async (jobs: Job[]) => {
    m.getSyncSnapshot.mockResolvedValue(snapshot(jobs, 5));
    await renderApp();
    await waitFor(() => expect(latestSub().options.getCursor!()).toBe(5));
  };
  const cancel = (id: string) => act(async () => { await props.DownloadsPanel.onCancel(id); });
  const press = (name: string) => act(async () => { fireEvent.click(screen.getByRole('button', { name })); });

  it('does not ask when nothing was downloaded yet', async () => {
    m.cancelJob.mockResolvedValue(job('a', 'cancelled'));
    await open([withData('a', 'queued', 0)]);
    await cancel('a');
    expect(m.cancelJob).toHaveBeenCalledWith('a');
    expect(screen.queryByRole('alertdialog')).toBeNull();
  });

  it('says how much is lost and offers to pause instead', async () => {
    m.pauseJob.mockResolvedValue(job('a', 'paused'));
    await open([withData('a', 'downloading', 3 * 1024 ** 2)]);
    await cancel('a');
    expect(screen.getByRole('alertdialog', { name: 'Cancel this download?' })).toHaveTextContent(
      '3.0 MiB already downloaded will be deleted. To keep it, choose Pause instead.',
    );
    expect(screen.getByRole('button', { name: 'Keep downloading' })).toHaveFocus();
    await press('Pause');
    expect(m.pauseJob).toHaveBeenCalledWith('a');
    expect(m.cancelJob).not.toHaveBeenCalled();
    expect(screen.queryByRole('alertdialog')).toBeNull();
  });

  it('offers a pause for a video that is being downloaded', async () => {
    await open([withData('v', 'downloading', 1024, 'media')]);
    await cancel('v');
    expect(screen.getByRole('alertdialog')).toHaveTextContent('To keep it, choose Pause instead.');
  });

  it('offers no pause for a live stream', async () => {
    m.cancelJob.mockResolvedValue(job('v', 'cancelled'));
    await open([{ ...withData('v', 'downloading', 1024, 'media'), mediaInfo: { title: '', duration: 0, thumbnail: '', url: '', formats: [], isLive: true } }]);
    await cancel('v');
    expect(screen.queryByRole('button', { name: 'Pause' })).toBeNull();
    expect(screen.getByRole('alertdialog')).not.toHaveTextContent('Pause');
    await press('Cancel download');
    expect(m.cancelJob).toHaveBeenCalledWith('v');
  });

  it('says that the files of a torrent stay', async () => {
    await open([withData('t', 'downloading', 3 * 1024 ** 3, 'torrent')]);
    await cancel('t');
    expect(screen.getByRole('alertdialog')).toHaveTextContent(
      'The torrent is removed from qBittorrent. The 3.0 GiB already downloaded stay on your disk. To continue later, choose Pause instead.',
    );
    expect(screen.getByRole('alertdialog')).not.toHaveTextContent('deleted');
  });

  it('names qBittorrent only for its own torrents', async () => {
    await open([{ ...withData('t', 'downloading', 1024, 'torrent'), engine: 'torrent' }, withData('u', 'paused', 1024, 'torrent')]);
    await cancel('t');
    expect(screen.getByRole('alertdialog')).toHaveTextContent('The torrent is removed. The 1.0 KiB already downloaded stay on your disk.');
    await act(async () => { await props.DownloadsPanel.onBulkAction('cancel', ['t', 'u']); });
    expect(screen.getByRole('alertdialog')).toHaveTextContent('The torrents are removed. What they have already downloaded stays on your disk.');
  });

  it.each([
    [['t', 'u'], 'The torrents are removed from qBittorrent. What they have already downloaded stays on your disk.'],
    [['t', 'a'], 'What they have already downloaded will be deleted. Files of torrents stay on your disk.'],
  ])('says for several downloads which files stay (%s)', async (ids, text) => {
    await open([withData('t', 'downloading', 1024, 'torrent'), withData('u', 'paused', 1024, 'torrent'), withData('a', 'downloading', 1024)]);
    await act(async () => { await props.DownloadsPanel.onBulkAction('cancel', ids); });
    expect(screen.getByRole('alertdialog')).toHaveTextContent(text);
  });

  it('asks in the queue view too', async () => {
    await open([withData('a', 'queued', 1024)]);
    act(() => props.AppShell.onViewModeChange('queue'));
    await act(async () => { await props.QueueSection.onCancel('a'); });
    await press('Keep downloading');
    expect(m.cancelJob).not.toHaveBeenCalled();
  });

  it('closes the question when the download finishes meanwhile', async () => {
    await open([withData('a', 'downloading', 1024)]);
    await cancel('a');
    act(() => latestSub().options.onEvent('job.completed', job('a', 'completed'), 6));
    expect(screen.queryByRole('alertdialog')).toBeNull();
    act(() => latestSub().options.onEvent('job.updated', withData('a', 'downloading', 1024), 7));
    expect(screen.queryByRole('alertdialog')).toBeNull();
  });

  it('asks once for several downloads', async () => {
    m.bulkAction.mockImplementation(async (_action, ids) => results(ids));
    await open([withData('a', 'downloading', 1024), withData('b', 'queued', 0)]);
    await act(async () => { await props.DownloadsPanel.onBulkAction('cancel', ['a', 'b']); });
    expect(screen.getByRole('alertdialog', { name: 'Cancel 2 downloads?' })).toHaveTextContent(
      'What they have already downloaded will be deleted.',
    );
    await press('Cancel 2 downloads');
    expect(m.bulkAction).toHaveBeenCalledWith('cancel', ['a', 'b']);
  });
});

describe('App: browser and desktop', () => {
  it('offers folder and file buttons only where they work', async () => {
    await renderApp();
    expect(props.DownloadsPanel.onShowFile).toBeUndefined();
    expect(props.DownloadForm.onPickFolder).toBeUndefined();
    cleanup();

    m.hasDesktopFiles.mockReturnValue(true);
    m.showJobFile.mockRejectedValue(new Error('The file was moved.'));
    await renderApp();
    expect(props.DownloadForm.onPickFolder).toBe(m.pickFolder);
    await act(async () => { await props.DownloadsPanel.onShowFile('a'); });
    expect(m.showJobFile).toHaveBeenCalledWith('a');
    expect(screen.getByRole('alert')).toHaveTextContent('The file was moved.');
  });

  it('offers a folder from a browser in the downloads view, but not in front of another dialog', async () => {
    await renderApp();
    act(() => props.AppShell.onViewModeChange('queue'));
    act(() => props.DownloadsPanel.onOpenSettings('media-auth'));
    act(() => m.onFolderLink.mock.calls[0][0]('https://drive.google.com/drive/folders/x'));
    expect(screen.queryByTestId('queue-section')).not.toBeInTheDocument();
    expect(props.DownloadForm.browserFolder).toBeUndefined();
    act(() => props.SettingsPanel.onClose());
    expect(props.DownloadForm.browserFolder).toBe('https://drive.google.com/drive/folders/x');
    act(() => props.DownloadForm.onBrowserFolderDone());
    expect(props.DownloadForm.browserFolder).toBe('');
  });

  it('opens the settings where another part of the page needs them, and passes on changed categories', async () => {
    m.getCategories.mockResolvedValueOnce([{ id: 'c1', name: 'Films' }] as never);
    m.getSettings.mockRejectedValueOnce(new Error('busy'));
    await renderApp();
    expect(props.DownloadsPanel.categoryNames.get('c1')).toBe('Films');
    const loads = m.getSettings.mock.calls.length;
    act(() => props.DownloadsPanel.onOpenSettings('media-auth'));
    expect(props.SettingsPanel.initialSection).toBe('media-auth');
    // The first attempt to load the settings failed, so opening them tries again.
    await waitFor(() => expect(m.getSettings).toHaveBeenCalledTimes(loads + 1));

    const version = props.DownloadForm.categoriesVersion;
    m.getCategories.mockResolvedValueOnce([{ id: 'c1', name: 'Movies' }] as never);
    act(() => props.SettingsPanel.onCategoriesChanged());
    expect(props.DownloadForm.categoriesVersion).toBe(version + 1);
    await waitFor(() => expect(props.DownloadsPanel.categoryNames.get('c1')).toBe('Movies'));
  });
});
