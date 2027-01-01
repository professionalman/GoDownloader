import { Loader2 } from 'lucide-react';
import type { Job } from '../../types';
import type { SettingsSection } from '../../settingsSections';
import {
  cx,
  firewallHint,
  formatBytes,
  formatClock,
  formatSpeed,
  formatEta,
  getMediaSizeEstimate,
  getCompletedDisplaySize,
  isUnexpectedWebPage,
} from '../../downloadUi';
import { JobMessage } from './JobMessage';

interface JobProgressProps {
  job: Job;
  onOpenSettings?: (section: SettingsSection) => void;
  onNewLink?: (id: string) => void;
}

export function JobProgress({ job, onOpenSettings, onNewLink }: JobProgressProps) {
  const isDownloading = job.status === 'downloading';
  const isPaused = job.status === 'paused';
  const continuesLater = job.status === 'queued' && job.completedBytes > 0;
  const isCompleted = job.status === 'completed';
  const isAnalyzing = job.status === 'analyzing';
  const isProcessing = job.status === 'processing';
  const isTorrentJob = job.type === 'torrent';

  const mediaInfo = job.mediaInfo;
  const mediaEstimate = getMediaSizeEstimate(mediaInfo);

  const totalBytesDisplay = mediaEstimate.combinesSeparateAudio
    ? mediaEstimate.totalBytes
      ? `~${formatBytes(mediaEstimate.totalBytes)} est.`
      : 'Size unavailable'
    : job.totalBytes > 0
    ? `${formatBytes(job.totalBytes)}${isTorrentJob && job.status !== 'awaiting_selection' ? ' selected' : ''}`
    : 'Size unavailable';

  const formattedTimestamp = formatClock(new Date(job.updatedAt || job.createdAt));

  const isIndeterminateDownloading = isDownloading && job.progress <= 0 && job.completedBytes <= 0;

  return (
    <div className="mt-2">
      {isAnalyzing && (
        <div className="flex items-center gap-2 text-xs text-info">
          <Loader2 className="size-3.5 animate-spin" aria-hidden="true" />
          <span>
            {isTorrentJob
              ? 'Fetching torrent metadata…'
              : 'Analyzing media…'}
          </span>
        </div>
      )}
      {isAnalyzing && firewallHint(job) && <p className="mt-1 text-xs text-muted-foreground">{firewallHint(job)}</p>}

      {isProcessing && (
        <div className="space-y-1.5">
          <div className="h-1.5 w-full overflow-hidden rounded-full bg-surface-2">
            <div className="h-full w-full animate-pulse bg-info" />
          </div>
          <div className="flex justify-between text-xs text-info font-medium">
            <span>Preparing the finished file…</span>
            <span>Processing</span>
          </div>
        </div>
      )}

      {isIndeterminateDownloading && (
        <div className="space-y-1.5">
          <div className="h-1.5 w-full overflow-hidden rounded-full bg-surface-2">
            <div className="h-full w-full animate-pulse bg-primary" />
          </div>
          <div className="flex justify-between text-xs font-medium text-primary">
            <span>{job.type === 'media' ? 'Starting video download…' : 'Starting download…'}</span>
          </div>
        </div>
      )}

      {((isDownloading && !isIndeterminateDownloading) || isPaused || continuesLater) && (
        <div className="space-y-1.5">
          <div className="h-1.5 w-full overflow-hidden rounded-full bg-surface-2">
            <div
              className={cx(
                'h-full transition-all duration-300',
                isDownloading ? 'bg-primary' : 'bg-muted-foreground'
              )}
              style={{ width: `${Math.min(job.progress, 100)}%` }}
            />
          </div>
          <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1 text-xs">
            <div className="flex items-center gap-2">
              <span className="num font-medium text-foreground">
                {job.progress.toFixed(1)}%
              </span>
              <span className="num text-muted-foreground">
                {formatBytes(job.completedBytes)} / {totalBytesDisplay}
              </span>
            </div>

            {isDownloading && (
              <div className="flex items-center gap-3">
                <span className="num text-foreground font-medium">
                  {formatSpeed(job.speedBytesPerSecond)}
                </span>
                <span className="num text-muted-foreground">
                  ETA {formatEta(job.etaSeconds)}
                </span>
              </div>
            )}

            {isPaused && (
              <span className="font-medium text-muted-foreground">Paused</span>
            )}
          </div>
        </div>
      )}

      {isCompleted && (
        <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-muted-foreground">
          <span className="num font-medium text-foreground">{getCompletedDisplaySize(job)}</span>
          <span>Finished at {formattedTimestamp}</span>
        </div>
      )}

      {isUnexpectedWebPage(job) && (
        <p className="mt-1 text-xs text-warning">
          This link returned a web page, not a file. If you expected a file, open the link in your browser and copy the
          direct download link.
        </p>
      )}

      {/* A job that is not failed carries what it is waiting for in job.error. JobQueueStatus shows it for queued ones. */}
      {!isCompleted && job.status !== 'queued' && job.status !== 'cancelled' && (
        <JobMessage job={job} onOpenSettings={onOpenSettings} onNewLink={onNewLink} />
      )}
    </div>
  );
}
