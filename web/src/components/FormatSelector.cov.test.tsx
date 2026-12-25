import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import type { Job, MediaFormat, MediaInfo } from '../types';
import {
  FormatSelector,
  formatBytes,
  formatDuration,
  getCodecCategory,
  getEstimatedDownloadSize,
  groupAudioFormats,
  groupVideoFormats,
  parseFPS,
  parseResolutionHeight,
} from './FormatSelector';

function fmt(overrides: Partial<MediaFormat>): MediaFormat {
  return {
    formatId: 'x',
    ext: '',
    resolution: '',
    fileSize: 0,
    vcodec: 'none',
    acodec: 'none',
    fps: 0,
    quality: '',
    note: '',
    ...overrides,
  };
}

function makeJob(mediaInfo: MediaInfo | undefined): Job {
  return {
    id: 'mj',
    source: 'https://video.example/watch',
    name: 'Media',
    status: 'awaiting_selection',
    type: 'media',
    progress: 0,
    totalBytes: 0,
    completedBytes: 0,
    speedBytesPerSecond: 0,
    etaSeconds: 0,
    engine: 'ytdlp',
    networkPolicy: {
      downloadLimitBytesPerSecond: 0,
      proxy: { mode: 'disabled' },
      retryPolicy: { maxAttempts: 3, retryWaitSeconds: 5 },
      timeoutPolicy: { connectTimeoutSeconds: 10, requestTimeoutSeconds: 30 },
    },
    effectiveDownloadLimitBytesPerSecond: 0,
    createdAt: '2026-01-01T00:00:00Z',
    updatedAt: '2026-01-01T00:00:00Z',
    mediaInfo,
  } as Job;
}

function info(formats: MediaFormat[], extra: Partial<MediaInfo> = {}): MediaInfo {
  return { title: 'Clip', duration: 0, thumbnail: '', url: 'u', formats, ...extra };
}

const MB = 1024 * 1024;

describe('FormatSelector pure helpers', () => {
  it.each([
    [undefined, '—'],
    [0, '—'],
    [512, '512.0 B'],
    [1536, '1.5 KB'],
    [3 * MB, '3.0 MB'],
  ])('formatBytes(%s) = %s', (input, expected) => {
    expect(formatBytes(input)).toBe(expected);
  });

  it.each([
    [undefined, '—'],
    [-5, '—'],
    [65, '1:05'],
    [3725, '1:02:05'],
  ])('formatDuration(%s) = %s', (input, expected) => {
    expect(formatDuration(input)).toBe(expected);
  });

  it.each([
    [undefined, 'Unknown', 99],
    ['none', 'Unknown', 99],
    ['avc1.64001F', 'H.264', 1],
    ['h264', 'H.264', 1],
    ['vp8', 'VP9', 2],
    ['VP9', 'VP9', 2],
    ['av01.0.08M.08', 'AV1', 3],
    ['hev1.1.6.L93', 'HEV1', 4],
    ['.weird', '.WEIRD', 4],
  ])('getCodecCategory(%s) -> %s', (input, name, priority) => {
    const c = getCodecCategory(input);
    expect(c.name).toBe(name);
    expect(c.priority).toBe(priority);
  });

  it.each([
    [undefined, undefined, 0],
    ['4k', '', 2160],
    ['', '1440p', 1440],
    ['', '1080p', 1080],
    ['', '720p', 720],
    ['', '480p', 480],
    ['', '360p', 360],
    ['', '240p', 240],
    ['', '144p', 144],
    ['1280x720', '', 720],
    ['720 x 1280', '', 720],
    ['', '900p', 900],
    ['tiny', 'none', 0],
  ])('parseResolutionHeight(%s, %s) = %s', (res, note, expected) => {
    expect(parseResolutionHeight(res, note)).toBe(expected);
  });

  it.each([
    [29.97, undefined, 30],
    [0, undefined, 0],
    [0, '60fps', 60],
    [0, '1080p50', 50],
    [0, 'plain', 0],
  ])('parseFPS(%s, %s) = %s', (fps, note, expected) => {
    expect(parseFPS(fps, note)).toBe(expected);
  });

  it('estimates progressive and audio-only sizes without combining', () => {
    expect(getEstimatedDownloadSize(fmt({ vcodec: 'avc1', acodec: 'mp4a', fileSize: 10 }))).toEqual({
      videoSize: 10, audioSize: undefined, totalSize: 10, isCombinedEstimate: false,
    });
    expect(getEstimatedDownloadSize(fmt({ acodec: 'opus', fileSize: 0 }))).toEqual({
      videoSize: undefined, audioSize: undefined, totalSize: undefined, isCombinedEstimate: false,
    });
    expect(getEstimatedDownloadSize(fmt({ vcodec: 'vp9', fileSize: 5 }), fmt({ acodec: 'opus', fileSize: 0 }))).toEqual({
      videoSize: 5, audioSize: undefined, totalSize: undefined, isCombinedEstimate: true,
    });
  });

  it('orders video formats by height, fps, codec, size and id, and labels unknown heights', () => {
    const formats = [
      fmt({ formatId: 'b', vcodec: 'avc1', resolution: '1920x1080', fileSize: 5 }),
      fmt({ formatId: 'a', vcodec: 'avc1', resolution: '1920x1080', fileSize: 5 }),
      fmt({ formatId: 'big', vcodec: 'avc1', resolution: '1920x1080', fileSize: 9 }),
      fmt({ formatId: 'vp', vcodec: 'vp9', resolution: '1920x1080', fileSize: 99 }),
      fmt({ formatId: 'hfr', vcodec: 'vp9', resolution: '1920x1080', fps: 60 }),
      fmt({ formatId: 'unk', vcodec: 'avc1', quality: 'Source' }),
      fmt({ formatId: 'unk2', vcodec: 'avc1', note: 'Mobile' }),
      fmt({ formatId: 'unk3', vcodec: 'avc1' }),
    ];
    const { groups, bestVideoFormat } = groupVideoFormats(formats);
    expect(bestVideoFormat?.formatId).toBe('hfr');
    expect(groups.map((g) => g.key)).toEqual(['1080p 60 FPS', '1080p', 'Mobile', 'Source', 'Video']);
    const g1080 = groups[1];
    expect(g1080.allFormats.map((f) => f.formatId)).toEqual(['big', 'a', 'b', 'vp']);
    expect(g1080.recommendedFormat.formatId).toBe('big');
    expect(groups[2].heightLabel).toBe('Mobile');
  });

  it('returns no groups when there are no video formats', () => {
    expect(groupVideoFormats([fmt({ acodec: 'opus' })])).toEqual({ groups: [], bestVideoFormat: null });
  });

  it('classifies audio formats and ranks by abr, parsed bitrate, size then id', () => {
    const { audioItems, bestAudioFormat } = groupAudioFormats([
      fmt({ formatId: 'progressive', vcodec: 'none', resolution: '1280x720' }),
      fmt({ formatId: 'q', quality: 'audio only', note: '48k' }),
      fmt({ formatId: 'r', resolution: 'audio only', abr: 160 }),
      fmt({ formatId: 'n2', acodec: 'opus', fileSize: 1 }),
      fmt({ formatId: 'n1', acodec: 'opus', fileSize: 1 }),
      fmt({ formatId: 'n3', acodec: 'opus', fileSize: 7 }),
    ]);
    expect(audioItems.map((f) => f.formatId)).toEqual(['r', 'q', 'n3', 'n1', 'n2']);
    expect(bestAudioFormat?.formatId).toBe('r');
    expect(groupAudioFormats([fmt({ vcodec: 'avc1', resolution: '1x1' })])).toEqual({ audioItems: [], bestAudioFormat: null });
  });
});

describe('FormatSelector component edge cases', () => {
  const video1080 = fmt({ formatId: 'v1080', vcodec: 'avc1.4d', resolution: '1920x1080', fileSize: 40 * MB, ext: 'mp4' });
  const video1080vp9 = fmt({ formatId: 'v1080vp9', vcodec: 'vp9', resolution: '1920x1080', fileSize: 30 * MB, ext: 'webm' });
  const video720prog = fmt({ formatId: 'v720', vcodec: 'avc1', acodec: 'mp4a', resolution: '1280x720', fps: 50, fileSize: 20 * MB, ext: 'mp4' });
  const video480nosize = fmt({ formatId: 'v480', vcodec: 'avc1', acodec: 'mp4a', resolution: '854x480', quality: '480p' });
  const audioHi = fmt({ formatId: 'a-hi', acodec: 'opus', abr: 160, fileSize: 4 * MB, ext: 'webm', note: 'medium' });
  const audioLo = fmt({ formatId: 'a-lo', acodec: 'mp4a.40.2', abr: 64, ext: '' });

  it('renders nothing without media info', () => {
    const { container } = render(<FormatSelector job={makeJob(undefined)} onSelect={vi.fn()} onClose={vi.fn()} />);
    expect(container).toBeEmptyDOMElement();
  });

  it('shows empty messages and disables confirm when there are no formats', () => {
    render(<FormatSelector job={makeJob(info([]))} onSelect={vi.fn()} onClose={vi.fn()} />);
    expect(screen.getByRole('tab', { name: 'Audio' })).toHaveAttribute('aria-selected', 'true');
    expect(screen.getByText('No audio formats available')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('tab', { name: 'Video' }));
    expect(screen.getByText('No video formats available')).toBeInTheDocument();
    expect(screen.getByTestId('format-footer-summary')).toHaveTextContent('No selection');
    expect(screen.getByTestId('format-confirm-button')).toBeDisabled();
  });

  it('starts on the audio tab for audio-only media and summarises a specific audio choice', () => {
    render(<FormatSelector job={makeJob(info([audioHi, audioLo], { duration: 61 }))} onSelect={vi.fn()} onClose={vi.fn()} />);
    expect(screen.getByText('Duration: 1:01')).toBeInTheDocument();
    expect(screen.getByTestId('format-footer-summary')).toHaveTextContent('Selected: Best available audio');
    expect(screen.getByTestId('format-confirm-button')).toHaveTextContent('Download Audio');

    fireEvent.keyDown(screen.getByTestId('audio-card-a-lo'), { key: ' ' });
    expect(screen.getByTestId('format-footer-summary')).toHaveTextContent('Selected: Audio (MP4A ) · Estimated size Size unavailable');
    fireEvent.click(screen.getByTestId('audio-card-a-hi'));
    // a-hi is the best audio format, so the footer returns to the best-audio summary.
    expect(screen.getByTestId('format-footer-summary')).toHaveTextContent('Selected: Best available audio');
    fireEvent.keyDown(screen.getByTestId('audio-card-a-lo'), { key: 'Tab' });
    expect(screen.getByTestId('format-footer-summary')).toHaveTextContent('Selected: Best available audio');

    fireEvent.click(screen.getByTestId('audio-card-a-lo'));
    fireEvent.keyDown(screen.getByTestId('best-audio-card'), { key: 'Enter' });
    expect(screen.getByTestId('best-audio-card')).toHaveAttribute('aria-pressed', 'true');
  });

  it('summarises an audio-tab selection that also carries a size and extension', () => {
    const a2 = fmt({ formatId: 'a-2', acodec: 'opus', abr: 96, fileSize: 2 * MB, ext: 'm4a' });
    render(<FormatSelector job={makeJob(info([audioHi, a2]))} onSelect={vi.fn()} onClose={vi.fn()} />);
    fireEvent.click(screen.getByTestId('audio-card-a-2'));
    expect(screen.getByTestId('format-footer-summary')).toHaveTextContent('Selected: Audio (OPUS .m4a) · Estimated size 2.0 MB');
  });

  it('selects an alternative codec with the keyboard (the parent card does not override it)', () => {
    render(<FormatSelector job={makeJob(info([video1080, video1080vp9, audioHi]))} onSelect={vi.fn()} onClose={vi.fn()} />);
    const summary = screen.getByTestId('format-footer-summary');
    fireEvent.click(screen.getByTestId('codec-options-toggle-1080p'));
    fireEvent.keyDown(screen.getByTestId('alt-codec-v1080vp9'), { key: 'Enter' });
    expect(summary).toHaveTextContent('Selected: 1080p (VP9)');
    // Enter on the "Codec options" button is not swallowed by the card (no preventDefault, no card selection).
    const toggle = screen.getByTestId('codec-options-toggle-1080p');
    const ev = new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true });
    toggle.dispatchEvent(ev);
    expect(ev.defaultPrevented).toBe(false);
    expect(summary).toHaveTextContent('Selected: 1080p (VP9)');
  });

  it('summarises specific video selections: separate streams, progressive and unknown-size', () => {
    render(
      <FormatSelector
        job={makeJob(info([video1080, video1080vp9, video720prog, video480nosize, audioHi], { thumbnail: 'https://t/x.jpg' }))}
        onSelect={vi.fn()}
        onClose={vi.fn()}
      />,
    );
    const summary = screen.getByTestId('format-footer-summary');
    expect(summary).toHaveTextContent('Selected: Best available video · Best available audio included');

    fireEvent.click(screen.getByTestId('codec-options-toggle-1080p'));
    // Mouse selection of an alternative codec.
    fireEvent.click(screen.getByTestId('alt-codec-v1080vp9'));
    expect(summary).toHaveTextContent('Selected: 1080p (VP9) · Video 30.0 MB + best audio 4.0 MB · Estimated total 34.0 MB');
    // Enter on the already-active alternative keeps it selected.
    fireEvent.keyDown(screen.getByTestId('alt-codec-v1080vp9'), { key: 'Enter' });
    expect(summary).toHaveTextContent('Selected: 1080p (VP9)');
    fireEvent.keyDown(screen.getByTestId('alt-codec-v1080vp9'), { key: 'a' });
    fireEvent.click(screen.getByTestId('alt-codec-v1080'));
    // v1080 is the overall best video, so the footer reverts to the best-video summary.
    expect(summary).toHaveTextContent('Selected: Best available video');

    fireEvent.keyDown(screen.getByTestId('video-card-720p 50 FPS'), { key: ' ' });
    expect(summary).toHaveTextContent('Selected: 720p 50 FPS (H.264) · Estimated size 20.0 MB · Audio included');

    fireEvent.click(screen.getByTestId('video-card-480p'));
    expect(summary).toHaveTextContent('Selected: 480p (H.264) · Estimated size Size unavailable · Audio included');
    expect(screen.getByTestId('video-card-480p')).toHaveTextContent('Size unavailable');

    fireEvent.keyDown(screen.getByTestId('video-card-480p'), { key: 'x' });
    fireEvent.keyDown(screen.getByTestId('best-video-card'), { key: ' ' });
    expect(summary).toHaveTextContent('Best available video');

    // Collapse the codec list again.
    fireEvent.click(screen.getByTestId('codec-options-toggle-1080p'));
    expect(screen.queryByTestId('alt-codec-v1080vp9')).not.toBeInTheDocument();

    // A broken thumbnail is hidden rather than removed.
    const img = screen.getByRole('img', { name: 'Clip' });
    fireEvent.error(img);
    expect(img.style.display).toBe('none');
  });

  it('shows unknown totals on the best card when the best video is a progressive stream without size', () => {
    render(<FormatSelector job={makeJob(info([video480nosize]))} onSelect={vi.fn()} onClose={vi.fn()} />);
    expect(screen.getByTestId('best-video-card')).toHaveTextContent('Size unavailable');
    expect(screen.getByTestId('best-video-breakdown')).toHaveTextContent('Best available audio included');
  });

  it('labels video-only streams without size as unknown on group cards and summaries', () => {
    const v = fmt({ formatId: 'vx', vcodec: 'av01', resolution: '640x360' });
    const v2 = fmt({ formatId: 'vy', vcodec: 'avc1', resolution: '1280x720', fileSize: MB });
    render(<FormatSelector job={makeJob(info([v, v2]))} onSelect={vi.fn()} onClose={vi.fn()} />);
    expect(screen.getByTestId('best-video-card')).toHaveTextContent('Size unavailable');
    expect(screen.getByTestId('breakdown-360p')).toHaveTextContent('Video: Size unavailable · Best audio: Size unavailable · Estimated total: Unknown');
    fireEvent.click(screen.getByTestId('video-card-360p'));
    expect(screen.getByTestId('format-footer-summary')).toHaveTextContent(
      'Selected: 360p (AV1) · Video Size unavailable + best audio Size unavailable · Estimated total Unknown',
    );
    // Switching tabs with no audio leaves the selection untouched.
    fireEvent.click(screen.getByRole('tab', { name: 'Audio' }));
    expect(screen.getByText('No audio formats available')).toBeInTheDocument();
    expect(screen.getByTestId('format-footer-summary')).toHaveTextContent('Selected: Audio (Unknown ) · Estimated size Size unavailable');
  });

  it('closes from the overlay but not from clicks inside the dialog', () => {
    const onClose = vi.fn();
    render(<FormatSelector job={makeJob(info([video1080]))} onSelect={vi.fn()} onClose={onClose} />);
    fireEvent.click(screen.getByRole('dialog'));
    expect(onClose).not.toHaveBeenCalled();
    fireEvent.click(screen.getByTestId('format-modal-overlay'));
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it('ignores overlay, tab, card and escape interactions while submitting', async () => {
    const onClose = vi.fn();
    let resolve!: () => void;
    const onSelect = vi.fn(() => new Promise<void>((r) => { resolve = r; }));
    render(<FormatSelector job={makeJob(info([video1080, video720prog, audioHi]))} onSelect={onSelect} onClose={onClose} />);
    fireEvent.click(screen.getByTestId('format-confirm-button'));
    await screen.findByText('Starting…');
    fireEvent.click(screen.getByTestId('format-modal-overlay'));
    fireEvent.keyDown(window, { key: 'Escape' });
    fireEvent.click(screen.getByTestId('video-card-720p 50 FPS'));
    expect(onClose).not.toHaveBeenCalled();
    expect(screen.getByTestId('best-video-card')).toHaveAttribute('aria-pressed', 'true');
    expect(onSelect).toHaveBeenCalledWith('mj', 'v1080');
    // A second confirm while pending does nothing.
    fireEvent.click(screen.getByTestId('format-confirm-button'));
    expect(onSelect).toHaveBeenCalledTimes(1);
    await act(async () => resolve());
  });

  it('shows a generic error for non-Error rejections and clears it on tab change', async () => {
    const onSelect = vi.fn().mockRejectedValue('nope');
    render(<FormatSelector job={makeJob(info([video1080, audioHi]))} onSelect={onSelect} onClose={vi.fn()} />);
    fireEvent.click(screen.getByTestId('format-confirm-button'));
    expect(await screen.findByTestId('format-error-banner')).toHaveTextContent('This format could not be selected. Try again.');
    fireEvent.click(screen.getByRole('tab', { name: 'Audio' }));
    await waitFor(() => expect(screen.queryByTestId('format-error-banner')).not.toBeInTheDocument());
    expect(screen.getByTestId('format-footer-summary')).toHaveTextContent('Selected: Best available audio');
  });

  it('falls back to the first format id when there is neither video nor audio', () => {
    const odd = fmt({ formatId: 'odd', vcodec: 'none', resolution: '100x100' });
    render(<FormatSelector job={makeJob(info([odd]))} onSelect={vi.fn()} onClose={vi.fn()} />);
    expect(screen.getByTestId('format-footer-summary')).toHaveTextContent('Selected: Audio (Unknown ) · Estimated size Size unavailable');
    expect(screen.getByTestId('format-confirm-button')).not.toBeDisabled();
  });

  it('uses a generic footer when the selected id is no longer present', () => {
    const v = fmt({ formatId: 'v', vcodec: 'avc1', resolution: '1280x720' });
    const { rerender } = render(<FormatSelector job={makeJob(info([v, audioHi]))} onSelect={vi.fn()} onClose={vi.fn()} />);
    fireEvent.click(screen.getByRole('tab', { name: 'Audio' }));
    fireEvent.click(screen.getByRole('tab', { name: 'Video' }));
    fireEvent.click(screen.getByRole('tab', { name: 'Audio' }));
    // Re-render with the selected audio format gone and a different best audio.
    rerender(<FormatSelector job={makeJob(info([v, audioLo]))} onSelect={vi.fn()} onClose={vi.fn()} />);
    expect(screen.getByTestId('format-footer-summary')).toHaveTextContent('Selected format');
  });
});
