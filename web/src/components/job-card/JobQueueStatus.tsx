import type { Job, QueuedJob } from '../../types';
import type { SettingsSection } from '../../settingsSections';
import { priorityLabel, queueWaitingText } from '../../downloadUi';
import { JobMessage } from './JobMessage';

interface JobQueueStatusProps {
  job: Job;
  queueEntry?: QueuedJob;
  /** When the download times begin again. */
  hoursBeginAt?: string;
  onOpenSettings?: (section: SettingsSection) => void;
}

export function JobQueueStatus({ job, queueEntry, hoursBeginAt, onOpenSettings }: JobQueueStatusProps) {
  if (job.status !== 'queued') return null;
  const waitingReason = queueEntry?.waitingReason;
  const waitsForEngine = waitingReason === 'waiting_for_engine';

  return (
    <div className="mt-2.5 rounded border border-border bg-surface-2/50 px-2.5 py-1.5 text-xs text-muted-foreground">
      <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
        {job.priority && (
          <span className="font-medium text-foreground">{priorityLabel(job.priority)} priority</span>
        )}
        {queueEntry?.position !== undefined && <span>Position #{queueEntry.position}</span>}
        {waitingReason && !waitsForEngine && (
          <span className="text-warning">· {queueWaitingText(waitingReason, undefined, hoursBeginAt)}</span>
        )}
      </div>
      {/* OBS-1: a queued job held by an engine outage carries its reason in job.error. */}
      <JobMessage
        job={job}
        fallback={waitsForEngine ? queueWaitingText(waitingReason) : undefined}
        onOpenSettings={onOpenSettings}
      />
    </div>
  );
}
