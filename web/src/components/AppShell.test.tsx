import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import App from '../App';
import * as api from '../api';
import type { Job, JobPriority, JobStatus } from '../types';
import { AppShell } from './AppShell';

const sse = vi.hoisted(() => {
  const listeners = new Map<string, () => void>();
  const source = {
    addEventListener: vi.fn((event: string, listener: () => void) => listeners.set(event, listener)),
    removeEventListener: vi.fn((event: string) => listeners.delete(event)),
    close: vi.fn(),
  };
  return { listeners, source };
});

const appHarness = vi.hoisted(() => ({
  submit: undefined as undefined | ((sources: string[], priority: JobPriority) => Promise<void>),
  sseCallback: undefined as undefined | ((eventType: string, job: Job) => void),
}));

vi.mock('../api', async () => {
  const actual = await vi.importActual<typeof import('../api')>('../api');
  return {
    ...actual,
    getJobs: vi.fn().mockResolvedValue([]),
    createJob: vi.fn(),
    getQueueSnapshot: vi.fn().mockResolvedValue({
      maxConcurrentDownloads: 3,
      runningDownloads: 0,
      queuedDownloads: 0,
      pausedDownloads: 0,
      items: [],
    }),
    getSettings: vi.fn().mockResolvedValue(null),
    getAppVersion: vi.fn().mockResolvedValue(null),
    subscribeEvents: vi.fn((options: import('../transport/types').EventSubscribeOptions) => {
      appHarness.sseCallback = (eventType: string, job: Job) => options.onEvent(eventType, job);
      if (options.onConnected) sse.listeners.set('open', options.onConnected);
      if (options.onError) sse.listeners.set('error', options.onError);
      return {
        close: sse.source.close,
      };
    }),
  };
});

vi.mock('./DownloadForm', () => ({
  DownloadForm: ({ onSubmit }: { onSubmit: (sources: string[], priority: JobPriority) => Promise<void> }) => {
    appHarness.submit = onSubmit;
    return <div>Download form</div>;
  },
}));
vi.mock('./JobList', () => ({
  JobList: ({ jobs }: { jobs: Job[] }) => (
    <div data-testid="job-list">
      {jobs.map((job) => <span key={job.id} data-job-id={job.id}>{`${job.id}:${job.status}`}</span>)}
    </div>
  ),
}));
vi.mock('./QueueSection', () => ({ QueueSection: () => <div>Queue section</div> }));
vi.mock('./SettingsPanel', () => ({
  SettingsPanel: ({ onClose }: { onClose: () => void }) => (
    <div data-testid="settings-panel">
      <span>Settings panel</span>
      <button type="button" onClick={onClose}>Close settings</button>
    </div>
  ),
}));
vi.mock('./FormatSelector', () => ({ FormatSelector: () => <div>Format selector</div> }));
vi.mock('./TorrentFileSelector', () => ({ TorrentFileSelector: () => <div>Torrent selector</div> }));

function makeJob(id: string, updatedAt: string, status: JobStatus): Job {
  return {
    id,
    updatedAt,
    status,
    source: 'https://example.com/media',
    name: id,
  } as Job;
}

describe('AppShell', () => {
  beforeEach(() => {
    sse.listeners.clear();
    appHarness.submit = undefined;
    appHarness.sseCallback = undefined;
    vi.clearAllMocks();
    vi.mocked(api.getJobs).mockResolvedValue([]);
    vi.mocked(api.createJob).mockReset();
    vi.mocked(api.getAppVersion).mockResolvedValue(null);
  });

  it('renders state-based desktop and compact navigation with counts and settings', () => {
    const onViewModeChange = vi.fn();
    const onOpenSettings = vi.fn();

    render(
      <AppShell
        viewMode="downloads"
        downloadCount={7}
        queueCount={2}
        connectionState="connected"
        appVersion="0.9.1"
        onViewModeChange={onViewModeChange}
        onOpenSettings={onOpenSettings}
      >
        <div>Existing content</div>
      </AppShell>,
    );

    const desktopNav = screen.getByRole('navigation', { name: 'Main navigation' });
    const compactNav = screen.getByRole('navigation', { name: 'Compact navigation' });
    expect(within(desktopNav).getByRole('button', { name: /Downloads/ })).toHaveAttribute('aria-current', 'page');
    expect(within(desktopNav).getByLabelText('7 downloads')).toBeInTheDocument();
    expect(within(compactNav).getByLabelText('2 queue')).toBeInTheDocument();
    expect(screen.getByText('Version 0.9.1')).toBeInTheDocument();
    expect(within(compactNav).getByText('v0.9.1')).toBeInTheDocument();
    expect(screen.queryByText(/0\.7/)).not.toBeInTheDocument();

    fireEvent.click(within(desktopNav).getByRole('button', { name: /Queue/ }));
    expect(onViewModeChange).toHaveBeenCalledWith('queue');
    fireEvent.click(screen.getByRole('button', { name: 'Settings' }));
    expect(onOpenSettings).toHaveBeenCalledOnce();
  });

  describe('build version label', () => {
    const shellProps = {
      viewMode: 'downloads' as const,
      downloadCount: 0,
      queueCount: 0,
      connectionState: 'connected' as const,
      onViewModeChange: vi.fn(),
      onOpenSettings: vi.fn(),
      children: <div />,
    };
    const compactNav = () => screen.getByRole('navigation', { name: 'Compact navigation' });

    it('follows the supplied build version in both layouts', () => {
      const { rerender } = render(<AppShell {...shellProps} appVersion="0.9.1" />);
      expect(within(compactNav()).getByText('v0.9.1')).toBeInTheDocument();
      expect(screen.getByText('Version 0.9.1')).toBeInTheDocument();

      rerender(<AppShell {...shellProps} appVersion="1.4.0" />);
      expect(within(compactNav()).getByText('v1.4.0')).toBeInTheDocument();
      expect(screen.getByText('Version 1.4.0')).toBeInTheDocument();
      expect(screen.queryByText(/0\.9\.1/)).not.toBeInTheDocument();
    });

    it('does not double the prefix when the build version already starts with v', () => {
      render(<AppShell {...shellProps} appVersion="v2.0.0" />);
      expect(within(compactNav()).getByText('v2.0.0')).toBeInTheDocument();
      expect(screen.getByText('Version 2.0.0')).toBeInTheDocument();
    });

    it.each([undefined, null, '', '   '])('shows no version label while the version is unknown (%j)', (appVersion) => {
      const { container } = render(<AppShell {...shellProps} appVersion={appVersion} />);
      expect(container.querySelector('.shell-compact-version')).toBeNull();
      expect(screen.queryByText(/^Version/)).not.toBeInTheDocument();
      expect(screen.queryByText(/v?\d+\.\d+/)).not.toBeInTheDocument();
    });

    it('shows a development build identity as reported', () => {
      render(<AppShell {...shellProps} appVersion="(devel)" />);
      expect(screen.getAllByText('(devel)')).toHaveLength(2);
      expect(screen.queryByText(/^Version/)).not.toBeInTheDocument();
    });

    it('App shows the version reported by the running build, and nothing before it arrives', async () => {
      let resolveVersion!: (version: string | null) => void;
      vi.mocked(api.getAppVersion).mockImplementation(() => new Promise((resolve) => {
        resolveVersion = resolve;
      }));
      render(<App />);
      expect(screen.queryByText(/^Version/)).not.toBeInTheDocument();
      expect(screen.queryByText(/^v\d/)).not.toBeInTheDocument();

      await act(async () => resolveVersion('3.2.1'));
      expect(await screen.findByText('Version 3.2.1')).toBeInTheDocument();
      expect(within(compactNav()).getByText('v3.2.1')).toBeInTheDocument();
    });

    it('App shows no version when the build cannot report one', async () => {
      vi.mocked(api.getAppVersion).mockResolvedValue(null);
      render(<App />);
      await waitFor(() => expect(api.getAppVersion).toHaveBeenCalled());
      expect(screen.queryByText(/^Version/)).not.toBeInTheDocument();
      expect(screen.queryByText(/^v\d/)).not.toBeInTheDocument();
    });
  });

  it('projects only the supplied EventSource lifecycle state', () => {
    const props = {
      viewMode: 'downloads' as const,
      downloadCount: 0,
      queueCount: 0,
      onViewModeChange: vi.fn(),
      onOpenSettings: vi.fn(),
      children: <div />,
    };
    const { rerender } = render(<AppShell {...props} connectionState="connecting" />);
    expect(screen.getByLabelText('GoDownloader Connecting')).toBeInTheDocument();

    rerender(<AppShell {...props} connectionState="connected" />);
    expect(screen.getByLabelText('GoDownloader Connected')).toBeInTheDocument();

    rerender(<AppShell {...props} connectionState="reconnecting" />);
    expect(screen.getByLabelText('GoDownloader Reconnecting')).toBeInTheDocument();
  });

  it('updates connection status from the event lifecycle and closes it', () => {
    const { unmount } = render(<App />);
    expect(screen.getByLabelText('GoDownloader Connecting')).toBeInTheDocument();

    act(() => sse.listeners.get('open')?.());
    expect(screen.getByLabelText('GoDownloader Connected')).toBeInTheDocument();

    act(() => sse.listeners.get('error')?.());
    expect(screen.getByLabelText('GoDownloader Reconnecting')).toBeInTheDocument();

    expect(api.subscribeEvents).toHaveBeenCalled();
    unmount();
    expect(sse.source.close).toHaveBeenCalledOnce();
  });

  it('keeps the newer SSE Job when the stale HTTP create response resolves later', async () => {
    const httpJob = makeJob('job-1', '2026-08-01T08:00:00Z', 'queued');
    const sseJob = makeJob('job-1', '2026-08-01T08:01:00Z', 'awaiting_selection');
    let resolveCreate!: (job: Job) => void;
    vi.mocked(api.createJob).mockImplementation(() => new Promise<Job>((resolve) => {
      resolveCreate = resolve;
    }));

    render(<App />);
    await waitFor(() => expect(appHarness.submit).toBeDefined());

    let submitPromise!: Promise<void>;
    act(() => {
      submitPromise = appHarness.submit!([httpJob.source], 'normal');
    });
    act(() => {
      appHarness.sseCallback?.('job.created', sseJob);
    });

    await waitFor(() => expect(screen.getByTestId('job-list')).toHaveTextContent('job-1:awaiting_selection'));
    await act(async () => {
      resolveCreate(httpJob);
      await submitPromise;
    });

    const jobList = screen.getByTestId('job-list');
    expect(jobList.querySelectorAll('[data-job-id="job-1"]')).toHaveLength(1);
    expect(jobList).toHaveTextContent('job-1:awaiting_selection');
  });

  it('opens SettingsPanel when clicking Settings button and hides it on close', async () => {
    render(<App />);
    expect(screen.queryByTestId('settings-panel')).not.toBeInTheDocument();

    // Settings button is in the header actions area, not in the navigation
    fireEvent.click(screen.getByRole('button', { name: 'Settings' }));

    expect(screen.getByTestId('settings-panel')).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Close settings' }));

    expect(screen.queryByTestId('settings-panel')).not.toBeInTheDocument();
  });
});

describe('AppShell error bar', () => {
  const shell = { downloadCount: 0, queueCount: 0, connectionState: 'connected' as const, onViewModeChange: vi.fn(), onOpenSettings: vi.fn(), children: null };

  it.each(['downloads', 'queue'] as const)('shows every line of a problem above the view %s until it is closed', (viewMode) => {
    const onDismissError = vi.fn();
    const { rerender } = render(<AppShell {...shell} viewMode={viewMode} error={'First line.\nSecond line.'} onDismissError={onDismissError} />);
    const bar = screen.getByRole('alert');
    expect(bar).toHaveTextContent('First line. Second line.');
    expect(within(bar).getByText(/First line/)).toHaveClass('whitespace-pre-line');
    fireEvent.click(within(bar).getByRole('button', { name: 'Dismiss error' }));
    expect(onDismissError).toHaveBeenCalledTimes(1);
    rerender(<AppShell {...shell} viewMode={viewMode} error="" onDismissError={onDismissError} />);
    expect(screen.queryByRole('alert')).toBeNull();
  });
});
