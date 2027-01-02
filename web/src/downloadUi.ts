import type {
  AppSettings,
  DirectEngine,
  FilenameConflictPolicy,
  Job,
  JobPriority,
  JobStatus,
  MediaFormat,
  MediaInfo,
  QueuedJob,
} from './types';

export type DownloadFilter =
  | 'Active'
  | 'Completed'
  | 'Failed'
  | 'Cancelled'
  | 'All';

export const DOWNLOAD_FILTERS: readonly DownloadFilter[] = [
  'Active',
  'Completed',
  'Failed',
  'Cancelled',
  'All',
];

export const ACTIVE_JOB_STATUSES: readonly JobStatus[] = [
  'analyzing',
  'awaiting_selection',
  'queued',
  'downloading',
  'paused',
  'processing',
  'seeding',
];

export function cx(...values: Array<string | false | null | undefined>): string {
  return values.filter(Boolean).join(' ');
}

export function formatBytes(bytes?: number, digits = 1): string {
  if (!bytes || bytes <= 0) return '0 B';
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  const index = Math.min(
    Math.floor(Math.log(bytes) / Math.log(1024)),
    units.length - 1,
  );
  const value = bytes / 1024 ** index;
  return `${value.toFixed(index === 0 ? 0 : digits)} ${units[index]}`;
}

export function formatSpeed(bytesPerSecond?: number): string {
  if (!bytesPerSecond || bytesPerSecond <= 0) return '—';
  const units = ['B/s', 'KB/s', 'MB/s', 'GB/s'];
  const index = Math.min(
    Math.floor(Math.log(bytesPerSecond) / Math.log(1000)),
    units.length - 1,
  );
  const value = bytesPerSecond / 1000 ** index;
  return `${value.toFixed(index === 0 ? 0 : 1)} ${units[index]}`;
}

export function formatEta(seconds?: number): string {
  if (!seconds || seconds <= 0) return '—';
  const hours = Math.floor(seconds / 3600);
  const minutes = Math.floor((seconds % 3600) / 60);
  const remainingSeconds = Math.floor(seconds % 60);

  if (hours > 0) return `${hours}h ${minutes}m`;
  if (minutes > 0) {
    return `${minutes}m ${remainingSeconds.toString().padStart(2, '0')}s`;
  }
  return `${remainingSeconds}s`;
}

export function formatDuration(seconds?: number): string {
  if (!seconds || seconds <= 0) return '0m';
  const hours = Math.floor(seconds / 3600);
  const minutes = Math.floor((seconds % 3600) / 60);
  return hours > 0 ? `${hours}h ${minutes}m` : `${minutes}m`;
}

export function jobStatusLabel(job: Job): string {
  if (job.status === 'awaiting_selection') {
    return job.type === 'torrent'
      ? 'Awaiting file selection'
      : 'Awaiting format';
  }

  const labels: Record<Exclude<JobStatus, 'awaiting_selection'>, string> = {
    analyzing: 'Analyzing',
    queued: 'Queued',
    downloading: 'Downloading',
    paused: 'Paused',
    processing: 'Processing',
    seeding: 'Seeding',
    completed: 'Completed',
    failed: 'Failed',
    cancelled: 'Cancelled',
  };

  return labels[job.status];
}

export function statusToneClass(status: JobStatus): string {
  switch (status) {
    case 'downloading':
      return 'border-primary/40 bg-primary/15 text-primary';
    case 'analyzing':
    case 'processing':
      return 'border-info/35 bg-info/12 text-info';
    case 'awaiting_selection':
      return 'border-warning/35 bg-warning/12 text-warning';
    case 'seeding':
    case 'completed':
      return 'border-success/35 bg-success/12 text-success';
    case 'failed':
      return 'border-destructive/40 bg-destructive/12 text-destructive';
    default:
      return 'border-border-strong bg-surface-2 text-muted-foreground';
  }
}

/** The days of the week, beginning with Sunday like Date.getDay(). */
export const DAY_NAMES: readonly string[] = [
  'Sunday',
  'Monday',
  'Tuesday',
  'Wednesday',
  'Thursday',
  'Friday',
  'Saturday',
];

const DAY_MS = 24 * 60 * 60 * 1000;

/** A time of the day, in the format of the browser. */
export function formatClock(time: Date): string {
  return time.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
}

function waitsUntil(hoursBeginAt?: string): string {
  if (!hoursBeginAt) return 'Waits for the download times';
  const begin = new Date(hoursBeginAt);
  const soon = begin.getTime() - Date.now() <= DAY_MS;
  return `Waits until ${soon ? '' : `${DAY_NAMES[begin.getDay()]}, `}${formatClock(begin)}`;
}

// queueWaitingText turns a queue entry's waiting-reason code into user-facing text. While a download engine is
// unavailable (OBS-1), the job's recorded reason (for example "Waiting for aria2: aria2 is not reachable …") is shown.
// hoursBeginAt is when the download times begin again.
export function queueWaitingText(waitingReason?: string, jobError?: string, hoursBeginAt?: string): string {
  switch (waitingReason) {
    case 'paused_by_user':
      return 'Paused by user';
    case 'waiting_for_hours':
      return waitsUntil(hoursBeginAt);
    case 'waiting_for_engine':
      return jobError || 'Waiting for the download engine to become available. GoDownloader retries automatically.';
    case 'waiting_for_slot':
    case undefined:
    case '':
      return 'Waiting for an available download slot';
    default:
      return waitingReason;
  }
}

/** The button that puts a waiting download first. While the download times hold it back, it also lets it begin. */
export function runNowLabel(waitingReason?: string): string {
  return waitingReason === 'waiting_for_hours' ? 'Start now' : 'Start next';
}

export function priorityLabel(priority?: JobPriority): string {
  switch (priority) {
    case 'high':
      return 'High';
    case 'low':
      return 'Low';
    default:
      return 'Normal';
  }
}

export function priorityToneClass(priority?: JobPriority): string {
  switch (priority) {
    case 'high':
      return 'border-warning/35 bg-warning/10 text-warning';
    case 'low':
      return 'border-border bg-surface-2 text-muted-foreground';
    default:
      return 'border-border-strong bg-surface-2 text-muted-foreground';
  }
}

export function torrentEngineName(job: Job): string {
  return job.engine === 'torrent' ? 'the built-in torrent engine' : 'qBittorrent';
}

/** Explains the question of the Windows firewall. Behind a proxy of the user nobody can connect, and Windows does not ask. */
export function firewallHint(job: Job): string | null {
  return job.engine === 'torrent' && job.networkPolicy?.proxy?.mode !== 'custom'
    ? 'Windows may ask whether to allow GoDownloader on your networks, because other people can connect to it. Torrents also work if you decline, only with fewer connections.'
    : null;
}

/** The engine that a torrent added now would use. */
export function usesBuiltInTorrents(settings?: AppSettings | null): boolean {
  return (settings?.network?.torrentEngine || settings?.torrentEngineAutomatic) === 'torrent';
}

/** The engine that a plain web link added now would use. */
export function directEngineInUse(settings?: AppSettings | null): DirectEngine {
  return settings?.network?.directEngine || settings?.directEngineAutomatic || 'native_http';
}

export function engineLabel(job: Job): string {
  if (job.type === 'media') return 'Media · yt-dlp';
  if (job.type === 'torrent') return job.engine === 'torrent' ? 'Torrent · built-in engine' : 'Torrent · qBittorrent';
  switch (job.engine) {
    case 'native_http':
      return 'Direct · built-in engine';
    case 'aria2':
      return 'Direct · aria2';
    default:
      return 'Direct';
  }
}

export const CONFLICT_POLICY_LABELS: Record<FilenameConflictPolicy, string> = {
  rename: 'Rename automatically',
  overwrite: 'Overwrite existing',
  fail: 'Fail if file exists',
  engine_managed: 'Handled by the torrent engine',
};

/** Removes "name:password@" from every link in text. */
export function hideCredentials(text: string): string {
  return text.replace(/([a-z][a-z0-9+.-]*:\/\/)[^/\s?#]*@/gi, '$1');
}

const OLD_SPACE_ERROR =
  /insufficient free space in (?:workdir )?(.+?) \(free: (\d+), required: \d+, reserve: (\d+), remaining: (\d+)\)/;
const STORAGE_CODE =
  /\b(?:INVALID_STORAGE_SELECTION|INVALID_DESTINATION|CATEGORY_NOT_FOUND|CATEGORY_NAME_CONFLICT|INSUFFICIENT_DISK_SPACE|FILE_CONFLICT|STORAGE_ERROR|FILE_IN_USE): /g;

/** The text of an error of the backend as it is shown to the user: without codes, raw byte numbers and passwords. */
export function errorText(raw: string): string {
  // Downloads that failed in 0.9.2 still have the old text. The new one is the sentence of storage.SpaceError.UserText.
  const space = OLD_SPACE_ERROR.exec(raw);
  if (space) {
    const [, dir, free, reserve, needed] = space;
    const drive = /^(?:[a-z]:|\\\\[^\\]+\\[^\\]+)/i.exec(dir)?.[0] ?? dir;
    return [
      `Not enough free space on ${drive}. `,
      Number(needed) > 0 ? `${formatBytes(Number(needed))} needed, ` : '',
      `${formatBytes(Number(free))} free.`,
      Number(reserve) > 0 ? ` GoDownloader keeps ${formatBytes(Number(reserve))} free (Settings > Storage).` : '',
    ].join('');
  }
  return hideCredentials(raw.replace(/^\[[A-Z0-9_]+\]\s*/, '').replace(STORAGE_CODE, ''));
}

function hasPageExtension(path?: string): boolean {
  return /\.html?$/i.test(path ?? '');
}

/** Whether a finished download is a web page although its link did not name one, as with the page of a video. */
export function isUnexpectedWebPage(job: Job): boolean {
  if (job.status !== 'completed' || job.type === 'media' || job.type === 'torrent') return false;
  if (!hasPageExtension(job.finalPath || job.name)) return false;
  try {
    return !hasPageExtension(new URL(job.source).pathname);
  } catch {
    return false;
  }
}

export function sourceDomain(source: string): string {
  const value = source.trim();
  if (value.toLowerCase().startsWith('magnet:')) return 'magnet';
  if (value.toLowerCase().endsWith('.torrent')) return 'torrent file';

  try {
    return new URL(value).hostname || hideCredentials(value);
  } catch {
    return hideCredentials(value) || 'unknown source';
  }
}

export function jobMatchesFilter(job: Job, filter: DownloadFilter): boolean {
  switch (filter) {
    case 'Active':
      return ACTIVE_JOB_STATUSES.includes(job.status);
    case 'Completed':
      return job.status === 'completed';
    case 'Failed':
      return job.status === 'failed';
    case 'Cancelled':
      return job.status === 'cancelled';
    default:
      return true;
  }
}

export function jobMatchesQuery(job: Job, query: string): boolean {
  const needle = query.trim().toLowerCase();
  if (!needle) return true;

  return [
    job.name,
    job.source,
    sourceDomain(job.source),
    job.destinationDir,
    job.finalPath,
    job.engine,
    job.type,
    job.categoryId,
  ]
    .filter((value): value is string => Boolean(value))
    .some((value) => value.toLowerCase().includes(needle));
}

export interface MediaSizeEstimate {
  selected?: MediaFormat;
  bestAudio?: MediaFormat;
  videoBytes?: number;
  audioBytes?: number;
  totalBytes?: number;
  combinesSeparateAudio: boolean;
}

function hasCodec(codec?: string): boolean {
  return Boolean(codec && codec !== 'none');
}

export function getMediaSizeEstimate(mediaInfo?: MediaInfo): MediaSizeEstimate {
  if (!mediaInfo?.selectedFormat) {
    return { combinesSeparateAudio: false };
  }

  const selected = mediaInfo.formats.find(
    (format) => format.formatId === mediaInfo.selectedFormat,
  );

  if (!selected) {
    return { combinesSeparateAudio: false };
  }

  const hasVideo = hasCodec(selected.vcodec);
  const hasAudio = hasCodec(selected.acodec);
  const selectedBytes = selected.fileSize > 0 ? selected.fileSize : undefined;

  if (!hasVideo || hasAudio) {
    return {
      selected,
      totalBytes: selectedBytes,
      audioBytes: !hasVideo ? selectedBytes : undefined,
      combinesSeparateAudio: false,
    };
  }

  const bestAudio = mediaInfo.bestAudioFormat;
  const audioBytes =
    bestAudio && bestAudio.fileSize > 0 ? bestAudio.fileSize : undefined;

  return {
    selected,
    bestAudio,
    videoBytes: selectedBytes,
    audioBytes,
    totalBytes:
      selectedBytes !== undefined && audioBytes !== undefined
        ? selectedBytes + audioBytes
        : undefined,
    combinesSeparateAudio: true,
  };
}

export function getCompletedDisplaySize(job: Job): string {
  if (job.totalBytes && job.totalBytes > 0) return formatBytes(job.totalBytes);
  if (job.completedBytes && job.completedBytes > 0) return formatBytes(job.completedBytes);
  const mediaEstimate = getMediaSizeEstimate(job.mediaInfo);
  if (mediaEstimate.totalBytes && mediaEstimate.totalBytes > 0) {
    return `~${formatBytes(mediaEstimate.totalBytes)} est.`;
  }
  return 'Size unavailable';
}

/**
 * The queue entries by download. Their position is the place among the downloads of the same priority, as the queue shows
 * it: the stored numbers only give the order, and can be 0 or occur more than once.
 */
export function queueEntryMap(items: readonly QueuedJob[]): Map<string, QueuedJob> {
  const entries = new Map<string, QueuedJob>();
  const counts = new Map<JobPriority, number>();
  for (const item of items) {
    const priority = item.job?.priority ?? 'normal';
    const position = (counts.get(priority) ?? 0) + 1;
    counts.set(priority, position);
    entries.set(item.jobId, { ...item, position });
  }
  return entries;
}
