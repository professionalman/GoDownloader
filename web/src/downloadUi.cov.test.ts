import { describe, it, expect } from 'vitest';
import {
  cx,
  formatBytes,
  formatSpeed,
  formatEta,
  formatDuration,
  jobStatusLabel,
  statusToneClass,
  queueWaitingText,
  priorityLabel,
  priorityToneClass,
  engineLabel,
  sourceDomain,
  jobMatchesFilter,
  jobMatchesQuery,
  getMediaSizeEstimate,
  getCompletedDisplaySize,
  queueEntryMap,
  DOWNLOAD_FILTERS,
} from './downloadUi';
import type { Job, JobStatus, MediaFormat, MediaInfo, QueuedJob } from './types';

const j = (over: Partial<Job>): Job => ({ id: 'j', name: 'n', source: 'https://ex.com/a', status: 'queued', type: 'direct', ...over }) as Job;

const fmt = (over: Partial<MediaFormat>): MediaFormat => ({ formatId: 'f', fileSize: 0, vcodec: 'none', acodec: 'none', ...over }) as MediaFormat;

describe('downloadUi formatting', () => {
  it('cx joins only truthy class names', () => {
    expect(cx('a', false, null, undefined, '', 'b')).toBe('a b');
    expect(cx()).toBe('');
  });

  it.each([
    [undefined, '0 B'],
    [-5, '0 B'],
    [512, '512 B'],
    [1536, '1.5 KiB'],
    [1024 ** 5 * 3, '3072.0 TiB'],
  ])('formatBytes(%s) = %s', (input, out) => {
    expect(formatBytes(input as number | undefined)).toBe(out);
  });

  it('formatBytes honours the digits argument', () => {
    expect(formatBytes(1024 * 1024 * 1.234, 2)).toBe('1.23 MiB');
  });

  it.each([
    [0, '—'],
    [999, '999 B/s'],
    [1500, '1.5 KB/s'],
    [5e12, '5000.0 GB/s'],
  ])('formatSpeed(%s) = %s', (input, out) => {
    expect(formatSpeed(input)).toBe(out);
  });

  it.each([
    [undefined, '—'],
    [7, '7s'],
    [65, '1m 05s'],
    [3725, '1h 2m'],
  ])('formatEta(%s) = %s', (input, out) => {
    expect(formatEta(input as number | undefined)).toBe(out);
  });

  it.each([
    [0, '0m'],
    [600, '10m'],
    [7260, '2h 1m'],
  ])('formatDuration(%s) = %s', (input, out) => {
    expect(formatDuration(input)).toBe(out);
  });
});

describe('downloadUi labels and tones', () => {
  it.each([
    ['analyzing', 'Analyzing'],
    ['queued', 'Queued'],
    ['downloading', 'Downloading'],
    ['paused', 'Paused'],
    ['processing', 'Processing'],
    ['seeding', 'Seeding'],
    ['completed', 'Completed'],
    ['failed', 'Failed'],
    ['cancelled', 'Cancelled'],
  ])('jobStatusLabel(%s) = %s', (status, label) => {
    expect(jobStatusLabel(j({ status: status as JobStatus }))).toBe(label);
  });

  it('awaiting_selection label depends on job type', () => {
    expect(jobStatusLabel(j({ status: 'awaiting_selection', type: 'torrent' }))).toBe('Awaiting file selection');
    expect(jobStatusLabel(j({ status: 'awaiting_selection', type: 'media' }))).toBe('Awaiting format');
  });

  it.each([
    ['downloading', 'text-primary'],
    ['analyzing', 'text-info'],
    ['processing', 'text-info'],
    ['awaiting_selection', 'text-warning'],
    ['seeding', 'text-success'],
    ['completed', 'text-success'],
    ['failed', 'text-destructive'],
    ['paused', 'text-muted-foreground'],
    ['cancelled', 'text-muted-foreground'],
  ])('statusToneClass(%s) contains %s', (status, tone) => {
    expect(statusToneClass(status as JobStatus)).toContain(tone);
  });

  it.each([
    ['paused_by_user', undefined, 'Paused by user'],
    ['waiting_for_engine', 'Waiting for aria2: down', 'Waiting for aria2: down'],
    ['waiting_for_engine', undefined, 'Waiting for the download engine to become available. GoDownloader retries automatically.'],
    ['waiting_for_slot', undefined, 'Waiting for an available download slot'],
    [undefined, undefined, 'Waiting for an available download slot'],
    ['', undefined, 'Waiting for an available download slot'],
    ['custom_reason', undefined, 'custom_reason'],
  ])('queueWaitingText(%s, %s)', (reason, err, out) => {
    expect(queueWaitingText(reason, err)).toBe(out);
  });

  it.each([
    ['high', 'High', 'text-warning'],
    ['low', 'Low', 'border-border bg-surface-2'],
    ['normal', 'Normal', 'border-border-strong'],
    [undefined, 'Normal', 'border-border-strong'],
  ])('priority %s', (p, label, tone) => {
    expect(priorityLabel(p as never)).toBe(label);
    expect(priorityToneClass(p as never)).toContain(tone);
  });

  it.each([
    ['media', 'Media · yt-dlp'],
    ['torrent', 'Torrent · qBittorrent'],
    ['direct', 'Direct · aria2'],
  ])('engineLabel(%s)', (type, label) => {
    expect(engineLabel(j({ type: type as Job['type'] }))).toBe(label);
  });

  it.each([
    ['  MAGNET:?xt=urn:btih:abc ', 'magnet'],
    ['C:/files/a.TORRENT', 'torrent file'],
    ['https://cdn.example.org/x', 'cdn.example.org'],
    ['file:///tmp/x', 'file:///tmp/x'],
    ['not a url', 'not a url'],
    ['   ', 'unknown source'],
  ])('sourceDomain(%j) = %s', (src, out) => {
    expect(sourceDomain(src)).toBe(out);
  });
});

describe('downloadUi filtering', () => {
  it('each filter matches the expected statuses', () => {
    const statuses: JobStatus[] = ['downloading', 'completed', 'failed', 'cancelled', 'seeding'];
    const table = Object.fromEntries(
      DOWNLOAD_FILTERS.map((f) => [f, statuses.filter((s) => jobMatchesFilter(j({ status: s }), f))]),
    );
    expect(table).toEqual({
      Active: ['downloading', 'seeding'],
      Completed: ['completed'],
      Failed: ['failed'],
      Cancelled: ['cancelled'],
      All: statuses,
    });
  });

  it('query matches any searchable field case-insensitively', () => {
    const job = j({ name: 'Movie', destinationDir: 'D:/Media', finalPath: 'D:/Media/x.mkv', engine: 'aria2', categoryId: 'cat-video' });
    expect(jobMatchesQuery(job, '   ')).toBe(true);
    expect(jobMatchesQuery(job, 'EX.COM')).toBe(true);
    expect(jobMatchesQuery(job, 'x.mkv')).toBe(true);
    expect(jobMatchesQuery(job, 'cat-video')).toBe(true);
    expect(jobMatchesQuery(job, 'ARIA')).toBe(true);
    expect(jobMatchesQuery(job, 'zzz')).toBe(false);
  });
});

describe('downloadUi media size estimates', () => {
  const video = fmt({ formatId: 'v', vcodec: 'avc1', fileSize: 1000 });
  const muxed = fmt({ formatId: 'm', vcodec: 'avc1', acodec: 'mp4a', fileSize: 1500 });
  const audioOnly = fmt({ formatId: 'a', acodec: 'opus', fileSize: 200 });
  const info = (selected: string | undefined, best?: MediaFormat): MediaInfo =>
    ({ selectedFormat: selected, formats: [video, muxed, audioOnly], bestAudioFormat: best }) as MediaInfo;

  it('returns no estimate without a selection or with an unknown selection', () => {
    expect(getMediaSizeEstimate(undefined)).toEqual({ combinesSeparateAudio: false });
    expect(getMediaSizeEstimate(info(undefined))).toEqual({ combinesSeparateAudio: false });
    expect(getMediaSizeEstimate(info('missing'))).toEqual({ combinesSeparateAudio: false });
  });

  it('audio-only selection reports its size as audio and total', () => {
    expect(getMediaSizeEstimate(info('a'))).toEqual({
      selected: audioOnly,
      totalBytes: 200,
      audioBytes: 200,
      combinesSeparateAudio: false,
    });
  });

  it('video-only selection with unknown audio size has no total', () => {
    const est = getMediaSizeEstimate(info('v', fmt({ formatId: 'b', acodec: 'opus', fileSize: 0 })));
    expect(est.combinesSeparateAudio).toBe(true);
    expect(est.videoBytes).toBe(1000);
    expect(est.audioBytes).toBeUndefined();
    expect(est.totalBytes).toBeUndefined();
    expect(getMediaSizeEstimate(info('v')).bestAudio).toBeUndefined();
  });

  it.each([
    [{ totalBytes: 2048 }, '2.0 KiB'],
    [{ totalBytes: 0, completedBytes: 1024 }, '1.0 KiB'],
    [{ mediaInfo: { selectedFormat: 'm', formats: [muxed] } as unknown as MediaInfo }, '~1.5 KiB est.'],
    [{ mediaInfo: { selectedFormat: 'z', formats: [] } as unknown as MediaInfo }, 'Size unavailable'],
    [{}, 'Size unavailable'],
  ])('getCompletedDisplaySize(%j) = %s', (over, out) => {
    expect(getCompletedDisplaySize(j(over as Partial<Job>))).toBe(out);
  });

  it('queueEntryMap indexes entries by job id', () => {
    const items = [{ jobId: 'a', position: 1 }, { jobId: 'b', position: 2 }] as unknown as QueuedJob[];
    const map = queueEntryMap(items);
    expect(map.size).toBe(2);
    expect(map.get('b')).toBe(items[1]);
    expect(map.get('c')).toBeUndefined();
  });
});
