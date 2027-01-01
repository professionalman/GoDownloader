import { describe, it, expect, vi } from 'vitest';
import {
  cx,
  formatBytes,
  formatSpeed,
  formatEta,
  formatDuration,
  jobStatusLabel,
  statusToneClass,
  queueWaitingText,
  runNowLabel,
  priorityLabel,
  priorityToneClass,
  engineLabel,
  errorText,
  isUnexpectedWebPage,
  sourceDomain,
  jobMatchesFilter,
  jobMatchesQuery,
  getMediaSizeEstimate,
  getCompletedDisplaySize,
  queueEntryMap,
  DOWNLOAD_FILTERS,
} from './downloadUi';
import type { Job, JobPriority, JobStatus, MediaFormat, MediaInfo, QueuedJob } from './types';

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

  // The clock is written as the PC does it, with 24 or with 12 hours.
  it.each([
    ['today', new Date(2027, 0, 4, 23, 0), /^Waits until (23:00|11:00\s?PM)$/i],
    ['tomorrow, within 24 hours', new Date(2027, 0, 5, 7, 30), /^Waits until 0?7:30(\s?AM)?$/i],
    ['tomorrow, later', new Date(2027, 0, 5, 23, 0), /^Waits until Tuesday, (23:00|11:00\s?PM)$/i],
    ['on another day', new Date(2027, 0, 10, 23, 0), /^Waits until Sunday, (23:00|11:00\s?PM)$/i],
  ])('says when the download times begin: %s', (_when, begin, text) => {
    vi.useFakeTimers({ now: new Date(2027, 0, 4, 12, 0) }); // a Monday
    try {
      expect(queueWaitingText('waiting_for_hours', undefined, begin.toISOString())).toMatch(text);
    } finally {
      vi.useRealTimers();
    }
  });

  it('does not name a time that is not known', () => {
    expect(queueWaitingText('waiting_for_hours')).toBe('Waits for the download times');
  });

  it.each([
    ['waiting_for_hours', 'Start now'],
    ['waiting_for_slot', 'Start next'],
    ['waiting_for_engine', 'Start next'],
    [undefined, 'Start next'],
  ])('runNowLabel(%s)', (reason, label) => {
    expect(runNowLabel(reason)).toBe(label);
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
    ['media', 'ytdlp', 'Media · yt-dlp'],
    ['torrent', 'qbittorrent', 'Torrent · qBittorrent'],
    ['torrent', 'torrent', 'Torrent · built-in engine'],
    ['download', 'native_http', 'Direct · built-in engine'],
    ['download', 'aria2', 'Direct · aria2'],
    ['download', '', 'Direct'],
  ])('engineLabel(%s, %s)', (type, engine, label) => {
    expect(engineLabel(j({ type, engine }))).toBe(label);
  });

  it('shows an error without codes, passwords and raw byte numbers', () => {
    const old = (dir: string, numbers: string) =>
      `failed to start queued download: INSUFFICIENT_DISK_SPACE: insufficient free space in ${dir} (${numbers})`;
    expect(errorText(old('C:\\Users\\me\\Downloads', 'free: 1073741824, required: 5905580032, reserve: 536870912, remaining: 5368709120'))).toBe(
      'Not enough free space on C:. 5.0 GiB needed, 1.0 GiB free. GoDownloader keeps 512.0 MiB free (Settings > Storage).',
    );
    expect(errorText(old('workdir \\\\nas\\share\\x', 'free: 2048, required: 0, reserve: 0, remaining: 0'))).toBe(
      'Not enough free space on \\\\nas\\share. 2.0 KiB free.',
    );
    expect(errorText('INVALID_DESTINATION: invalid custom destination path')).toBe('invalid custom destination path');
    expect(errorText('[ENGINE_ERROR] The engine\nis gone')).toBe('The engine\nis gone');
    expect(errorText('Get "https://me:s3c%40ret@host.example/a?u=x@y": EOF')).toBe('Get "https://host.example/a?u=x@y": EOF');
    expect(errorText('The server reported an error (503).')).toBe('The server reported an error (503).');
  });

  it.each([
    ['https://site.example/watch/12', { finalPath: 'D:\\x\\12.html' }, true],
    ['https://site.example/', { name: 'download.HTM' }, true],
    ['https://site.example/doc.html?x=1', { finalPath: 'D:\\x\\doc.html' }, false],
    ['https://site.example/a.zip', { finalPath: 'D:\\x\\a.zip', name: 'a.html' }, false],
    ['https://site.example/watch/12', { finalPath: 'D:\\x\\12.html', status: 'downloading' as const }, false],
    ['https://site.example/watch/12', { finalPath: 'D:\\x\\12.html', type: 'media' }, false],
  ])('recognises a web page that was saved instead of a file: %s %o', (source, over, expected) => {
    expect(isUnexpectedWebPage(j({ source, status: 'completed', type: 'download', ...over }))).toBe(expected);
  });

  it.each([
    ['  MAGNET:?xt=urn:btih:abc ', 'magnet'],
    ['C:/files/a.TORRENT', 'torrent file'],
    ['https://cdn.example.org/x', 'cdn.example.org'],
    ['file:///tmp/x', 'file:///tmp/x'],
    ['not a url', 'not a url'],
    ['   ', 'unknown source'],
    ['https://me:secret@cdn.example.org/x', 'cdn.example.org'],
    ['https://me:secret@bad host/x', 'https://bad host/x'],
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
    expect(map.get('b')).toEqual(items[1]);
    expect(map.get('c')).toBeUndefined();
  });

  it('queueEntryMap counts the places of each priority, whatever numbers are stored', () => {
    const entry = (jobId: string, position: number, priority?: JobPriority) => ({ jobId, position, job: j({ id: jobId, priority }) });
    const items = [entry('h', 4, 'high'), entry('first', 0), entry('stopped', 1, 'normal'), entry('also stopped', 1)];
    const places = [...queueEntryMap(items as unknown as QueuedJob[])].map(([id, { position }]) => [id, position]);
    expect(places).toEqual([['h', 1], ['first', 1], ['stopped', 2], ['also stopped', 3]]);
  });
});
