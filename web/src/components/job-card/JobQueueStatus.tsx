import type { Job, QueuedJob } from '../../types';
import { priorityLabel, queueWaitingText } from '../../downloadUi';

interface JobQueueStatusProps {
  job: Job;
  queueEntry?: QueuedJob;
}

export function JobQueueStatus({ job, queueEntry }: JobQueueStatusProps) {
  if (job.status !== 'queued') return null;

  return (
    <div className="mt-2.5 rounded border border-border bg-surface-2/50 px-2.5 py-1.5 text-xs text-muted-foreground">
      <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
        {job.priority && (
          <span className="font-medium text-foreground">
            {priorityLabel(job.priority)} Lane
          </span>
        )}
        {queueEntry?.position !== undefined && (
          <span>Position #{queueEntry.position}</span>
        )}
        {queueEntry?.waitingReason && queueEntry.waitingReason !== 'waiting_for_engine' && (
          <span className="text-warning">· {queueWaitingText(queueEntry.waitingReason)}</span>
        )}
      </div>
      {/* OBS-1: a queued job held by an engine outage carries its reason in job.error. */}
      {job.error && (
        <p className="mt-1 text-warning" role="status">{job.error}</p>
      )}
    </div>
  );
}
