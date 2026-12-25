import { describe, expect, it, vi, beforeEach } from 'vitest';
import { render, screen, fireEvent, waitFor } from '@testing-library/react';
import { SettingsPanel } from './SettingsPanel';
import { groupAudioFormats } from './FormatSelector';
import { JobQueueStatus } from './job-card/JobQueueStatus';
import { queueWaitingText } from '../downloadUi';
import type { Job, MediaFormat } from '../types';

vi.mock('../api', () => ({
  createCategory: vi.fn(),
  deleteCategory: vi.fn(),
  getCategories: vi.fn().mockResolvedValue([]),
  updateCategory: vi.fn(),
  getDesktopPreferences: vi.fn().mockResolvedValue(null),
  setCloseToTray: vi.fn(),
  setAutostart: vi.fn(),
  hasSupportBundle: vi.fn().mockReturnValue(false),
  hasBrowserConnections: () => false,
  exportSupportBundle: vi.fn(),
}));

const settings = {
  queue: { maxConcurrentDownloads: 3 },
  storage: {
    defaultDownloadDirectory: 'C:\Downloads',
    effectiveDefaultDownloadDirectory: 'C:\Downloads',
    temporaryDirectory: 'C:\Temp',
    effectiveTemporaryDirectory: 'C:\Temp',
    minimumFreeSpaceBytes: 1073741824,
    effectiveMinimumFreeSpaceBytes: 1073741824,
    defaultConflictPolicy: 'rename' as const,
    effectiveDefaultConflictPolicy: 'rename' as const,
    overrides: { defaultDownloadDirectory: false, temporaryDirectory: false, minimumFreeSpaceBytes: false, defaultConflictPolicy: false },
  },
};

// OBS-7: General/Storage show Save and Discard only when something changed.
describe('OBS-7 settings footer', () => {
  beforeEach(() => vi.clearAllMocks());

  it('shows only Close until a General field changes, then Save/Discard; Discard restores the value', async () => {
    const onSave = vi.fn().mockResolvedValue(undefined);
    const onClose = vi.fn();
    render(<SettingsPanel settings={settings as never} onSave={onSave} onClose={onClose} />);

    expect(screen.queryByRole('button', { name: 'Save changes' })).not.toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Discard changes' })).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    expect(onClose).toHaveBeenCalledTimes(1);

    const input = screen.getByDisplayValue('3') as HTMLInputElement;
    fireEvent.change(input, { target: { value: '5' } });
    expect(screen.getByRole('button', { name: 'Save changes' })).toBeInTheDocument();
    expect(screen.getByText(/Unsaved changes/)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Close' })).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Discard changes' }));
    expect((screen.getByDisplayValue('3') as HTMLInputElement).value).toBe('3');
    expect(screen.queryByRole('button', { name: 'Save changes' })).not.toBeInTheDocument();
    expect(onSave).not.toHaveBeenCalled();
  });

  it('saves the edited value', async () => {
    const onSave = vi.fn().mockResolvedValue(undefined);
    render(<SettingsPanel settings={settings as never} onSave={onSave} onClose={vi.fn()} />);
    fireEvent.change(screen.getByDisplayValue('3'), { target: { value: '4' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
    await waitFor(() => expect(onSave).toHaveBeenCalledWith(expect.objectContaining({ queue: { maxConcurrentDownloads: 4 } })));
  });
});

// OBS-6: progressive formats with unknown codecs but a picture size are not audio choices.
describe('OBS-6 audio tab', () => {
  const fmt = (o: Partial<MediaFormat>): MediaFormat => ({
    formatId: 'x', ext: 'mp4', resolution: '', fileSize: 0, vcodec: '', acodec: '', fps: 0, quality: '', note: '', ...o,
  } as MediaFormat);

  it('excludes progressive http-* formats and keeps real audio formats', () => {
    const { audioItems } = groupAudioFormats([
      fmt({ formatId: 'http-720p', resolution: '1280x720', quality: '720p' }),
      fmt({ formatId: 'http-360p', resolution: '640x360', quality: '360p' }),
      fmt({ formatId: 'hls-audio-high', quality: 'audio only', acodec: '' }),
      fmt({ formatId: 'opus', vcodec: 'none', acodec: 'opus', abr: 160 }),
    ]);
    expect(audioItems.map((f) => f.formatId).sort()).toEqual(['hls-audio-high', 'opus']);
  });
});

// OBS-1: a queued job held by an engine outage shows why it is waiting.
describe('OBS-1 queue waiting text', () => {
  it('maps codes to readable text', () => {
    expect(queueWaitingText('waiting_for_slot')).toBe('Waiting for an available download slot');
    expect(queueWaitingText(undefined)).toBe('Waiting for an available download slot');
    expect(queueWaitingText('paused_by_user')).toBe('Paused by user');
    expect(queueWaitingText('waiting_for_engine', 'Waiting for aria2: down. GoDownloader retries automatically.'))
      .toBe('Waiting for aria2: down. GoDownloader retries automatically.');
    expect(queueWaitingText('waiting_for_engine')).toMatch(/retries automatically/);
  });

  it('shows the engine wait reason on the job card and no raw code', () => {
    const job = { id: 'j1', status: 'queued', priority: 'normal', error: 'Waiting for aria2: aria2 is not reachable. GoDownloader retries automatically.' } as Job;
    render(<JobQueueStatus job={job} queueEntry={{ jobId: 'j1', position: 1, action: 'start', waitingReason: 'waiting_for_engine' } as never} />);
    expect(screen.getByRole('status')).toHaveTextContent('aria2 is not reachable');
    expect(screen.queryByText(/waiting_for_engine/)).not.toBeInTheDocument();
  });

  it('shows friendly slot text instead of the raw waiting_for_slot code', () => {
    const job = { id: 'j2', status: 'queued', priority: 'normal' } as Job;
    render(<JobQueueStatus job={job} queueEntry={{ jobId: 'j2', position: 2, action: 'start', waitingReason: 'waiting_for_slot' } as never} />);
    expect(screen.getByText(/Waiting for an available download slot/)).toBeInTheDocument();
    expect(screen.queryByText(/waiting_for_slot/)).not.toBeInTheDocument();
  });
});
