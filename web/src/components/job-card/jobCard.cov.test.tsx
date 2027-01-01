import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { Job, JobCapabilities } from '../../types';
import * as api from '../../api';
import { clearJobCapabilitiesCache } from '../../hooks/useJobCapabilities';
import { JobCard } from './JobCard';
import { JobCardHeader, JobCardMeta } from './JobCardHeader';
import { JobPrimaryAction } from './JobPrimaryAction';
import { JobActionsMenu } from './JobActionsMenu';
import { JobProgress } from './JobProgress';
import { JobSeedingStatus } from './JobSeedingStatus';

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
    engine: 'aria2',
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
  } as Job;
}

function caps(state: Partial<Record<Exclude<keyof JobCapabilities, 'directLinks'>, { supported: boolean; mutableNow: boolean }>> = {}): JobCapabilities {
  const keys: Array<Exclude<keyof JobCapabilities, 'directLinks'>> = [
    'pause', 'resume', 'cancel', 'retry', 'downloadLimit', 'uploadLimit', 'proxy', 'userAgent',
    'customHeaders', 'retryPolicy', 'timeoutPolicy', 'connections', 'fileSelection', 'trackers', 'seedingPolicy',
  ];
  const out = {} as JobCapabilities;
  for (const k of keys) out[k] = state[k] ?? { supported: true, mutableNow: true };
  return out;
}

const off = { supported: true, mutableNow: false };

describe('JobPrimaryAction', () => {
  type Props = Parameters<typeof JobPrimaryAction>[0];
  function renderAction(job: Job, extra: Partial<Props> = {}) {
    const onAction = vi.fn();
    render(<JobPrimaryAction job={job} capabilities={null} pendingAction={false} onAction={onAction} {...extra} />);
    return onAction;
  }

  it('pauses a downloading job when capabilities allow pausing', () => {
    const onPause = vi.fn();
    const onAction = renderAction(makeJob(), { capabilities: caps(), onPause });
    fireEvent.click(screen.getByRole('button', { name: 'Pause' }));
    expect(onAction).toHaveBeenCalledWith(onPause);
  });

  it('allows pausing while the capabilities are unknown', () => {
    const onPause = vi.fn();
    renderAction(makeJob(), { onPause, pendingAction: true });
    expect(screen.getByRole('button', { name: 'Pause' })).toBeDisabled();
  });

  it.each([
    ['pause not mutable now', makeJob(), caps({ pause: off })],
    ['a video that cannot be paused now', makeJob({ type: 'media' }), caps({ pause: off })],
  ])('hides pause for %s', (_label, job, capabilities) => {
    renderAction(job, { capabilities, onPause: vi.fn() });
    expect(screen.queryByRole('button', { name: 'Pause' })).not.toBeInTheDocument();
  });

  it('hides pause when no pause handler is supplied', () => {
    const { container } = render(
      <JobPrimaryAction job={makeJob()} capabilities={caps()} pendingAction={false} onAction={vi.fn()} />,
    );
    expect(container).toBeEmptyDOMElement();
  });

  it('resumes a paused job unless resume is not mutable', () => {
    const onResume = vi.fn();
    const onAction = renderAction(makeJob({ status: 'paused' }), { onResume });
    fireEvent.click(screen.getByRole('button', { name: 'Resume' }));
    expect(onAction).toHaveBeenCalledWith(onResume);
  });

  it('hides resume when the engine cannot resume right now', () => {
    renderAction(makeJob({ status: 'paused' }), { onResume: vi.fn(), capabilities: caps({ resume: off }) });
    expect(screen.queryByRole('button', { name: 'Resume' })).not.toBeInTheDocument();
  });

  it.each([
    ['awaiting_selection', undefined],
    ['analyzing', { title: 't', duration: 1, thumbnail: '', url: '', formats: [{ formatId: 'f' }] }],
  ] as const)('offers format selection for media jobs in %s', (status, mediaInfo) => {
    const onSelectFormat = vi.fn();
    renderAction(makeJob({ id: 'm1', type: 'media', status, mediaInfo: mediaInfo as Job['mediaInfo'] }), { onSelectFormat });
    fireEvent.click(screen.getByRole('button', { name: 'Select format' }));
    expect(onSelectFormat).toHaveBeenCalledWith('m1');
  });

  it('does not offer format selection while analysis has no formats', () => {
    renderAction(
      makeJob({ type: 'media', status: 'analyzing', mediaInfo: { title: '', duration: 0, thumbnail: '', url: '', formats: [] } }),
      { onSelectFormat: vi.fn() },
    );
    expect(screen.queryByRole('button', { name: 'Select format' })).not.toBeInTheDocument();
  });

  it('offers torrent file selection for torrents awaiting selection', () => {
    const onSelectTorrentFiles = vi.fn();
    renderAction(makeJob({ id: 't1', type: 'torrent', status: 'awaiting_selection' }), { onSelectTorrentFiles });
    fireEvent.click(screen.getByRole('button', { name: 'Select files' }));
    expect(onSelectTorrentFiles).toHaveBeenCalledWith('t1');
  });

  it('retries failed jobs, but not cancelled ones, which the backend refuses', () => {
    const onRetry = vi.fn();
    const onAction = renderAction(makeJob({ status: 'failed' }), { onRetry });
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(onAction).toHaveBeenCalledWith(onRetry);
    cleanup();
    renderAction(makeJob({ status: 'cancelled' }), { onRetry });
    expect(screen.queryByRole('button', { name: 'Retry' })).not.toBeInTheDocument();
  });

  it('hides retry when retry is not mutable now', () => {
    renderAction(makeJob({ status: 'failed' }), { onRetry: vi.fn(), capabilities: caps({ retry: off }) });
    expect(screen.queryByRole('button', { name: 'Retry' })).not.toBeInTheDocument();
  });

  it('stops seeding through onAction', () => {
    const onStopSeeding = vi.fn();
    const onAction = renderAction(makeJob({ status: 'seeding', type: 'torrent' }), { onStopSeeding });
    fireEvent.click(screen.getByRole('button', { name: 'Stop seeding' }));
    expect(onAction).toHaveBeenCalledWith(onStopSeeding);
  });

  it('renders nothing for queued jobs', () => {
    const { container } = render(
      <JobPrimaryAction job={makeJob({ status: 'queued' })} capabilities={null} pendingAction={false} onAction={vi.fn()} onOpenFolder={vi.fn()} />,
    );
    expect(container).toBeEmptyDOMElement();
  });
});

describe('JobActionsMenu', () => {
  type Props = Parameters<typeof JobActionsMenu>[0];
  function renderMenu(job: Job, extra: Partial<Props> = {}) {
    const props: Props = {
      job,
      detailsOpen: false,
      onToggleDetails: vi.fn(),
      onAction: vi.fn(),
      ...extra,
    };
    render(<JobActionsMenu {...props} />);
    fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
    return props;
  }

  const originalClipboard = Object.getOwnPropertyDescriptor(navigator, 'clipboard');

  afterEach(() => {
    vi.useRealTimers();
    if (originalClipboard) {
      Object.defineProperty(navigator, 'clipboard', originalClipboard);
    } else {
      delete (navigator as { clipboard?: unknown }).clipboard;
    }
  });

  it('cancels an active job and closes the menu', () => {
    const onCancel = vi.fn();
    const props = renderMenu(makeJob(), { onCancel, onDelete: vi.fn() });
    const menu = screen.getByRole('menu', { name: 'Job options' });
    expect(within(menu).queryByRole('menuitem', { name: 'Retry' })).not.toBeInTheDocument();
    // Active job: Delete is disabled with a hint.
    const del = within(menu).getByRole('menuitem', { name: /Delete/ });
    expect(del).toBeDisabled();
    expect(del).toHaveAttribute('title', 'Cancel the download first');

    fireEvent.click(within(menu).getByRole('menuitem', { name: 'Cancel' }));
    expect(props.onAction).toHaveBeenCalledWith(onCancel);
    expect(screen.queryByRole('menu')).not.toBeInTheDocument();
  });

  it('retries and deletes a failed job', () => {
    const onRetry = vi.fn();
    const onDelete = vi.fn();
    const props = renderMenu(makeJob({ id: 'f1', status: 'failed' }), { onRetry, onDelete, onCancel: vi.fn() });
    fireEvent.click(screen.getByRole('menuitem', { name: 'Retry' }));
    expect(props.onAction).toHaveBeenCalledWith(onRetry);

    fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Delete' }));
    expect(onDelete).toHaveBeenCalledWith('f1');
    expect(screen.queryByRole('menu')).not.toBeInTheDocument();
  });

  it.each(['completed', 'seeding'] as const)('opens the folder for %s jobs', (status) => {
    const onOpenFolder = vi.fn();
    const props = renderMenu(makeJob({ status }), { onOpenFolder, onCancel: vi.fn() });
    expect(screen.queryByRole('menuitem', { name: 'Cancel' })).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('menuitem', { name: 'Open downloads folder' }));
    expect(props.onAction).toHaveBeenCalledWith(onOpenFolder);
  });

  it('toggles details and labels the item by current state', () => {
    const onToggleDetails = vi.fn();
    renderMenu(makeJob(), { detailsOpen: true, onToggleDetails });
    fireEvent.click(screen.getByRole('menuitem', { name: 'Hide details' }));
    expect(onToggleDetails).toHaveBeenCalledTimes(1);
    expect(screen.queryByRole('menu')).not.toBeInTheDocument();
  });

  it('closes on Escape and on outside mousedown but not on inside mousedown', () => {
    renderMenu(makeJob());
    fireEvent.keyDown(document, { key: 'Enter' });
    expect(screen.getByRole('menu')).toBeInTheDocument();
    fireEvent.keyDown(document, { key: 'Escape' });
    expect(screen.queryByRole('menu')).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
    fireEvent.mouseDown(screen.getByRole('menu'));
    expect(screen.getByRole('menu')).toBeInTheDocument();
    fireEvent.mouseDown(document.body);
    expect(screen.queryByRole('menu')).not.toBeInTheDocument();
  });

  it('copies the source URL and reverts the label after two seconds', async () => {
    vi.useFakeTimers();
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true });
    renderMenu(makeJob({ source: 'https://copy.me/x' }));
    await act(async () => {
      fireEvent.click(screen.getByRole('menuitem', { name: 'Copy source URL' }));
    });
    expect(writeText).toHaveBeenCalledWith('https://copy.me/x');
    expect(screen.getByRole('menuitem', { name: 'Copied URL' })).toBeInTheDocument();
    act(() => {
      vi.advanceTimersByTime(2000);
    });
    expect(screen.getByRole('menuitem', { name: 'Copy source URL' })).toBeInTheDocument();
  });

  it('ignores clipboard failures', async () => {
    const writeText = vi.fn().mockRejectedValue(new Error('denied'));
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true });
    renderMenu(makeJob());
    await act(async () => {
      fireEvent.click(screen.getByRole('menuitem', { name: 'Copy source URL' }));
    });
    expect(writeText).toHaveBeenCalled();
    expect(screen.getByRole('menuitem', { name: 'Copy source URL' })).toBeInTheDocument();
  });
});

describe('JobCardHeader and JobCardMeta', () => {
  it('toggles selection with the job id and falls back to Untitled', () => {
    const onToggleSelect = vi.fn();
    render(<JobCardHeader job={makeJob({ id: 'sel', name: '' })} selected onToggleSelect={onToggleSelect} />);
    const box = screen.getByRole('checkbox', { name: 'Select Untitled' });
    expect(box).toBeChecked();
    fireEvent.click(box);
    expect(onToggleSelect).toHaveBeenCalledWith('sel');
  });

  it('shows a media thumbnail and swaps to the icon when it fails to load', () => {
    const { container } = render(
      <JobCardHeader
        job={makeJob({ type: 'media', mediaInfo: { title: '', duration: 0, thumbnail: 'https://i/x.jpg', url: '', formats: [] } })}
        selected={false}
      />,
    );
    const img = container.querySelector('img')!;
    expect(img).toHaveAttribute('src', 'https://i/x.jpg');
    expect(screen.queryByRole('checkbox')).not.toBeInTheDocument();
    fireEvent.error(img);
    expect(container.querySelector('img')).toBeNull();
    expect(container.querySelector('svg')).not.toBeNull();
  });

  it('renders an icon placeholder for torrent jobs', () => {
    const { container } = render(<JobCardHeader job={makeJob({ type: 'torrent' })} selected={false} />);
    expect(container.querySelector('img')).toBeNull();
    expect(container.querySelector('svg')).not.toBeNull();
  });

  it('titles unnamed jobs with their source', () => {
    render(<JobCardMeta job={makeJob({ name: '', source: 'https://host.example/x', priority: 'high' })} />);
    expect(screen.getByTitle('https://host.example/x')).toHaveTextContent('Untitled');
    expect(screen.getByText('High')).toBeInTheDocument();
  });
});

describe('JobProgress', () => {
  it('says why an active download is waiting, and nothing once it goes on', () => {
    const reason = 'No network connection. GoDownloader continues as soon as it is back.';
    const { rerender } = render(<JobProgress job={makeJob({ error: reason })} />);
    expect(screen.getByRole('status')).toHaveTextContent(reason);
    rerender(<JobProgress job={makeJob()} />);
    expect(screen.queryByRole('status')).not.toBeInTheDocument();
    rerender(<JobProgress job={makeJob({ status: 'failed', error: 'boom' })} />);
    expect(screen.queryByRole('status')).not.toBeInTheDocument();
    expect(screen.getByRole('alert')).toHaveTextContent('boom');
  });
});

describe('JobSeedingStatus', () => {
  it('renders nothing unless the job is seeding', () => {
    const { container } = render(<JobSeedingStatus job={makeJob({ status: 'completed' })} />);
    expect(container).toBeEmptyDOMElement();
  });

  it('shows size only when torrent info is missing', () => {
    render(<JobSeedingStatus job={makeJob({ status: 'seeding', totalBytes: 2048 })} />);
    expect(screen.getByText('Seeding')).toBeInTheDocument();
    expect(screen.getByText('2.0 KiB')).toBeInTheDocument();
    expect(screen.queryByText(/Ratio:/)).not.toBeInTheDocument();
  });

  it('shows upload speed, peers and ratio from torrent info', () => {
    render(
      <JobSeedingStatus
        job={makeJob({
          status: 'seeding',
          torrentInfo: {
            name: 't', infoHash: 'h', totalSize: 1, seeders: 4, leechers: 2, uploaded: 1,
            uploadSpeed: 1500, ratio: 1.234, seedingTimeSeconds: 1,
          },
        })}
      />,
    );
    expect(screen.getByText('↑ 1.5 KB/s')).toBeInTheDocument();
    expect(screen.getByText('Peers: 4 S / 2 L')).toBeInTheDocument();
    expect(screen.getByText('Ratio: 1.23')).toBeInTheDocument();
  });
});

describe('JobCard', () => {
  beforeEach(() => {
    clearJobCapabilitiesCache();
    vi.mocked(api.getJobCapabilities).mockReset();
  });

  it('disables the primary action while an async action is pending, then re-enables it', async () => {
    vi.mocked(api.getJobCapabilities).mockResolvedValue(caps());
    let release!: () => void;
    const onPause = vi.fn(() => new Promise<void>((r) => { release = r; }));
    render(<JobCard job={makeJob({ id: 'p1' })} selected={false} onPause={onPause} />);
    const pause = await screen.findByRole('button', { name: 'Pause' });
    fireEvent.click(pause);
    expect(onPause).toHaveBeenCalledWith('p1');
    await waitFor(() => expect(pause).toBeDisabled());

    // A second click while pending is ignored.
    fireEvent.click(pause);
    expect(onPause).toHaveBeenCalledTimes(1);

    await act(async () => release());
    await waitFor(() => expect(pause).not.toBeDisabled());
  });

  it('runs menu actions through the shared handler', async () => {
    vi.mocked(api.getJobCapabilities).mockRejectedValue(new Error('offline'));
    const onCancel = vi.fn();
    render(<JobCard job={makeJob({ id: 'c1' })} selected onCancel={onCancel} />);
    fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Cancel' }));
    await waitFor(() => expect(onCancel).toHaveBeenCalledWith('c1'));
  });

  it('opens and closes details from the footer button and from the menu', async () => {
    vi.mocked(api.getJobCapabilities).mockResolvedValue(caps());
    render(<JobCard job={makeJob()} selected={false} />);
    const footer = screen.getByRole('button', { name: 'Show details' });
    expect(footer).toHaveAttribute('aria-expanded', 'false');
    fireEvent.click(footer);
    expect(screen.getByRole('button', { name: 'Hide details' })).toHaveAttribute('aria-expanded', 'true');

    fireEvent.click(screen.getByRole('button', { name: 'More actions' }));
    fireEvent.click(screen.getByRole('menuitem', { name: 'Hide details' }));
    expect(screen.getByRole('button', { name: 'Show details' })).toHaveAttribute('aria-expanded', 'false');
    await waitFor(() => expect(api.getJobCapabilities).toHaveBeenCalled());
  });
});
