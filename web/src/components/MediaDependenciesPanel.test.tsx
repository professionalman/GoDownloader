import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import * as api from '../api';
import type { ExternalDependencyStatus, MediaDependencyStatus } from '../types';
import { MediaDependenciesPanel } from './MediaDependenciesPanel';

vi.mock('../api', () => ({
  getMediaDependencyStatus: vi.fn(),
  installMediaComponent: vi.fn(),
}));

const dep = (tool: string, overrides: Partial<ExternalDependencyStatus> = {}): ExternalDependencyStatus => ({
  tool,
  state: 'available',
  available: true,
  version: '7.1.1',
  ownership: 'external_user',
  source: 'system_path',
  restartRequired: false,
  ...overrides,
});

function status(overrides: Partial<MediaDependencyStatus> = {}): MediaDependencyStatus {
  return {
    ytdlp: {
      tool: 'yt-dlp',
      available: true,
      ownership: 'managed',
      authenticated: true,
      restartRequired: false,
      busy: false,
      platformSupported: true,
      canInstall: false,
      canUpdate: true,
    },
    ffmpeg: dep('ffmpeg'),
    ffprobe: dep('ffprobe', { source: 'alongside_ffmpeg' }),
    javascriptRuntime: { detected: true, runtime: 'deno', diagnostic: 'Deno was found on PATH.' },
    workflows: [
      { id: 'media_analysis', label: 'Analyze media links', requires: ['yt-dlp'], ready: true, advisory: false },
      { id: 'merge_video_audio', label: 'Download best quality', requires: ['yt-dlp', 'ffmpeg', 'ffprobe'], ready: true, advisory: false },
    ],
    ...overrides,
  };
}

describe('MediaDependenciesPanel', () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it('shows available external tools with source and ownership', async () => {
    vi.mocked(api.getMediaDependencyStatus).mockResolvedValue(status());
    render(<MediaDependenciesPanel />);
    const ffmpeg = await screen.findByLabelText('FFmpeg status');
    expect(within(ffmpeg).getByText('Available')).toBeInTheDocument();
    expect(within(ffmpeg).getByText('System-provided (PATH)')).toBeInTheDocument();
    expect(within(ffmpeg).getByText('You')).toBeInTheDocument();
    expect(within(screen.getByLabelText('FFprobe status')).getByText('Next to FFmpeg')).toBeInTheDocument();
    expect(screen.getByLabelText('Download best quality: ready')).toBeInTheDocument();
    expect(screen.getByText('Found (deno)')).toBeInTheDocument();
  });

  it('names a missing dependency instead of a generic failure', async () => {
    vi.mocked(api.getMediaDependencyStatus).mockResolvedValue(
      status({
        ffmpeg: dep('ffmpeg', { state: 'missing', available: false, version: undefined, source: 'none', diagnostic: 'FFmpeg was not found. Install FFmpeg and add it to PATH.' }),
        workflows: [
          {
            id: 'merge_video_audio',
            label: 'Download best quality',
            requires: ['yt-dlp', 'ffmpeg', 'ffprobe'],
            ready: false,
            advisory: false,
            diagnostic: 'Unavailable until FFmpeg is ready.',
          },
        ],
      }),
    );
    render(<MediaDependenciesPanel />);
    const ffmpeg = await screen.findByLabelText('FFmpeg status');
    expect(within(ffmpeg).getByText('Not found')).toBeInTheDocument();
    expect(within(ffmpeg).getByText(/Install FFmpeg and add it to PATH/)).toBeInTheDocument();
    expect(screen.getByLabelText('Download best quality: not ready')).toBeInTheDocument();
    expect(screen.getByText('Unavailable until FFmpeg is ready.')).toBeInTheDocument();
  });

  it('shows the backend workflow diagnostics verbatim for one, two and three missing tools', async () => {
    // The panel renders the backend's sentence as-is; the backend builds it grammatically (Sandbox finding D-2).
    vi.mocked(api.getMediaDependencyStatus).mockResolvedValue(
      status({
        workflows: [
          { id: 'media_analysis', label: 'Analyze media links', requires: ['yt-dlp'], ready: false, advisory: false, diagnostic: 'Unavailable until yt-dlp is ready.' },
          { id: 'merge_video_audio', label: 'Download best quality', requires: ['yt-dlp', 'ffmpeg', 'ffprobe'], ready: false, advisory: false, diagnostic: 'Unavailable until yt-dlp, FFmpeg, and FFprobe are ready.' },
          { id: 'subtitle_postprocessing', label: 'Embed subtitles', requires: ['yt-dlp', 'ffmpeg', 'ffprobe'], ready: false, advisory: false, diagnostic: 'Unavailable until FFmpeg and FFprobe are ready.' },
        ],
      }),
    );
    render(<MediaDependenciesPanel />);
    expect(within(await screen.findByLabelText('Analyze media links: not ready')).getByText('Unavailable until yt-dlp is ready.')).toBeInTheDocument();
    expect(within(screen.getByLabelText('Download best quality: not ready')).getByText('Unavailable until yt-dlp, FFmpeg, and FFprobe are ready.')).toBeInTheDocument();
    expect(within(screen.getByLabelText('Embed subtitles: not ready')).getByText('Unavailable until FFmpeg and FFprobe are ready.')).toBeInTheDocument();
    expect(screen.queryByText(/ and FFmpeg and /)).not.toBeInTheDocument();
    expect(screen.queryByText(/FFprobe is ready/)).not.toBeInTheDocument();
  });

  it('shows no diagnostic for a ready workflow', async () => {
    vi.mocked(api.getMediaDependencyStatus).mockResolvedValue(status());
    render(<MediaDependenciesPanel />);
    expect(await screen.findByLabelText('Download best quality: ready')).toBeInTheDocument();
    expect(screen.queryByText(/Unavailable until/)).not.toBeInTheDocument();
  });

  it('distinguishes an unusable executable and a pending restart', async () => {
    vi.mocked(api.getMediaDependencyStatus).mockResolvedValue(
      status({
        ffmpeg: dep('ffmpeg', { restartRequired: true, diagnostic: 'Restart GoDownloader to use it.' }),
        ffprobe: dep('ffprobe', { state: 'invalid', available: false, diagnostic: 'The FFmpeg folder executable does not identify itself as FFprobe.' }),
        javascriptRuntime: { detected: false, diagnostic: 'No Deno runtime was found on PATH.' },
      }),
    );
    render(<MediaDependenciesPanel />);
    expect(within(await screen.findByLabelText('FFmpeg status')).getByText('Restart required')).toBeInTheDocument();
    expect(within(screen.getByLabelText('FFprobe status')).getByText('Not usable')).toBeInTheDocument();
    expect(within(screen.getByLabelText('JavaScript runtime status')).getByText('Not found')).toBeInTheDocument();
  });

  it('reports a load failure and re-checks on demand', async () => {
    vi.mocked(api.getMediaDependencyStatus).mockRejectedValueOnce(new Error('backend unavailable')).mockResolvedValueOnce(status());
    render(<MediaDependenciesPanel />);
    expect(await screen.findByRole('alert')).toHaveTextContent('backend unavailable');
    expect(api.getMediaDependencyStatus).toHaveBeenCalledTimes(1);
  });

  it('re-checks when asked', async () => {
    vi.mocked(api.getMediaDependencyStatus).mockResolvedValue(status());
    render(<MediaDependenciesPanel />);
    fireEvent.click(await screen.findByRole('button', { name: /Re-check/i }));
    await waitFor(() => expect(api.getMediaDependencyStatus).toHaveBeenCalledTimes(2));
  });

  it('installs FFmpeg on request and asks for a restart', async () => {
    const managed = { component: 'ffmpeg' as const, installed: false, source: 'github.com/FFmpeg-Builds/FFmpeg-Builds', canInstall: true };
    vi.mocked(api.getMediaDependencyStatus)
      .mockResolvedValueOnce(status({ ffmpeg: dep('ffmpeg', { state: 'missing', available: false, source: 'none' }), managedFfmpeg: managed }))
      .mockResolvedValue(status({ ffmpeg: dep('ffmpeg', { source: 'managed', restartRequired: true }), managedFfmpeg: { ...managed, installed: true, version: '9.1' } }));
    vi.mocked(api.installMediaComponent).mockResolvedValue({ component: 'ffmpeg', version: '9.1', changed: true, restartRequired: true });
    render(<MediaDependenciesPanel />);
    const installer = await screen.findByLabelText('FFmpeg installer');
    expect(within(installer).getByText(/about 200 MB/)).toBeInTheDocument();
    fireEvent.click(within(installer).getByRole('button', { name: 'Install FFmpeg' }));
    expect(await screen.findByText('FFmpeg 9.1 installed. Restart GoDownloader to use it.')).toBeInTheDocument();
    expect(api.installMediaComponent).toHaveBeenCalledWith('ffmpeg');
    await waitFor(() => expect(within(screen.getByLabelText('FFmpeg installer')).getByRole('button', { name: 'Update FFmpeg' })).toBeInTheDocument());
    const ffmpeg = screen.getByLabelText('FFmpeg status');
    expect(within(ffmpeg).getByText('Installed by GoDownloader')).toBeInTheDocument();
    expect(within(ffmpeg).getByText('GoDownloader (installed on your request)')).toBeInTheDocument();
    expect(within(ffmpeg).getByText('Restart required')).toBeInTheDocument();
  });

  it('reports an up-to-date component, an install failure and an unsupported platform', async () => {
    vi.mocked(api.getMediaDependencyStatus).mockResolvedValue(status({
      javascriptRuntime: { detected: true, runtime: 'deno', source: 'managed', diagnostic: 'Deno installed by GoDownloader.', restartRequired: true },
      managedDeno: { component: 'deno', installed: true, version: '2.9.9', source: 'github.com/denoland/deno', canInstall: true },
      managedFfmpeg: { component: 'ffmpeg', installed: false, source: 'x', canInstall: false, reason: 'Managed FFmpeg is available on 64-bit Windows only.' },
    }));
    vi.mocked(api.installMediaComponent)
      .mockResolvedValueOnce({ component: 'deno', version: '2.9.9', changed: false, restartRequired: false })
      .mockRejectedValueOnce(new Error('download incomplete'));
    render(<MediaDependenciesPanel />);
    const deno = await screen.findByLabelText('Deno installer');
    expect(screen.getByText('Restart required')).toBeInTheDocument();
    expect(within(deno).getByText("GoDownloader's copy: Deno 2.9.9")).toBeInTheDocument();
    fireEvent.click(within(deno).getByRole('button', { name: 'Update Deno' }));
    expect(await screen.findByText('Deno 2.9.9 is already the latest version.')).toBeInTheDocument();
    fireEvent.click(within(screen.getByLabelText('Deno installer')).getByRole('button', { name: 'Update Deno' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('download incomplete');
    const ffmpegInstaller = screen.getByLabelText('FFmpeg installer');
    expect(within(ffmpegInstaller).getByRole('button', { name: 'Install FFmpeg' })).toBeDisabled();
    expect(within(ffmpegInstaller).getByText('Managed FFmpeg is available on 64-bit Windows only.')).toBeInTheDocument();
  });
});
