import { memo, useEffect, useState } from 'react';
import { ChevronDown, ChevronUp } from 'lucide-react';
import type { Job, QueuedJob } from '../../types';
import type { SettingsSection } from '../../settingsSections';
import { useJobCapabilities } from '../../hooks/useJobCapabilities';
import { cx, errorText } from '../../downloadUi';
import { JobCardHeader, JobCardMeta } from './JobCardHeader';
import { JobPrimaryAction } from './JobPrimaryAction';
import { JobActionsMenu } from './JobActionsMenu';
import { JobProgress } from './JobProgress';
import { JobQueueStatus } from './JobQueueStatus';
import { JobSeedingStatus } from './JobSeedingStatus';
import { JobDetails } from './JobDetails';

export interface JobCardProps {
  job: Job;
  queueEntry?: QueuedJob;
  /** When the download times begin again. */
  hoursBeginAt?: string;
  selected: boolean;
  hidden?: boolean;
  /** Called when the details open and close, and when the card goes away with open details. */
  onDetailsOpen?: (id: string, open: boolean) => void;
  onToggleSelect?: (id: string) => void;
  onRunNow?: (id: string) => void;
  onCancel?: (id: string) => void;
  onPause?: (id: string) => void;
  onResume?: (id: string) => void;
  onRetry?: (id: string) => void;
  /** Asks for another link to the same file. */
  onNewLink?: (id: string) => void;
  onDelete?: (id: string) => void;
  onOpenFolder?: () => void;
  onSelectFormat?: (id: string) => void;
  onSelectTorrentFiles?: (id: string) => void;
  onStopSeeding?: (id: string) => void;
  onJobUpdated?: (job: Job) => void;
  /** Desktop only: opens the folder with the finished file selected. Rejects when the file is gone. */
  onShowFile?: (id: string) => void;
  onOpenSettings?: (section: SettingsSection) => void;
  categoryName?: string;
}

/** States in which the engine decides what the card offers. Finished cards ask only when their details are open. */
const needsCapabilities = (job: Job) =>
  job.status !== 'completed' && job.status !== 'failed' && job.status !== 'cancelled';

function JobCardView({
  job,
  queueEntry,
  hoursBeginAt,
  selected,
  hidden,
  onDetailsOpen,
  onToggleSelect,
  onRunNow,
  onCancel,
  onPause,
  onResume,
  onRetry,
  onNewLink,
  onDelete,
  onOpenFolder,
  onSelectFormat,
  onSelectTorrentFiles,
  onStopSeeding,
  onJobUpdated,
  onShowFile,
  onOpenSettings,
  categoryName,
}: JobCardProps) {
  const [detailsOpen, setDetailsOpen] = useState(false);
  const [pendingAction, setPendingAction] = useState(false);
  const [actionError, setActionError] = useState<{ text: string; status: Job['status'] } | null>(null);

  useEffect(() => {
    if (!detailsOpen) return;
    onDetailsOpen?.(job.id, true);
    return () => onDetailsOpen?.(job.id, false);
  }, [detailsOpen, job.id, onDetailsOpen]);

  const { capabilities } = useJobCapabilities(detailsOpen || needsCapabilities(job) ? job : null);

  const handleAction = async (actionFn?: (id: string) => void) => {
    if (!actionFn || pendingAction) return;
    setPendingAction(true);
    setActionError(null);
    try {
      await actionFn(job.id);
    } catch (err: unknown) {
      const text = err instanceof Error ? errorText(err.message) : 'That did not work. Try again.';
      setActionError({ text, status: job.status });
    } finally {
      setPendingAction(false);
    }
  };

  return (
    <li
      hidden={hidden}
      className={cx(
        'rounded-lg border bg-surface p-3 transition-colors hover:border-border-strong',
        selected ? 'border-primary/45 bg-primary/[0.04]' : 'border-border'
      )}
    >
      <div className="grid grid-cols-[auto_minmax(0,1fr)] items-start gap-2.5">
        <JobCardHeader
          job={job}
          selected={selected}
          onToggleSelect={onToggleSelect}
        />

        <div className="min-w-0">
          <div className="grid grid-cols-[minmax(0,1fr)_auto] items-start gap-2.5">
            <JobCardMeta job={job} />

            <div className="flex shrink-0 items-center gap-1.5">
              <JobPrimaryAction
                job={job}
                capabilities={capabilities}
                pendingAction={pendingAction}
                waitingReason={queueEntry?.waitingReason}
                onRunNow={onRunNow}
                onPause={onPause}
                onResume={onResume}
                onRetry={onRetry}
                onOpenFolder={onOpenFolder}
                onShowFile={onShowFile}
                onSelectFormat={onSelectFormat}
                onSelectTorrentFiles={onSelectTorrentFiles}
                onStopSeeding={onStopSeeding}
                onAction={handleAction}
              />

              <JobActionsMenu
                job={job}
                detailsOpen={detailsOpen}
                onToggleDetails={() => setDetailsOpen((prev) => !prev)}
                onCancel={onCancel}
                onRetry={onRetry}
                onNewLink={onNewLink}
                onDelete={onDelete}
                onOpenFolder={onOpenFolder}
                onShowFile={onShowFile}
                onAction={handleAction}
              />
            </div>
          </div>

          <JobProgress job={job} onOpenSettings={onOpenSettings} onNewLink={onNewLink} />
          <JobQueueStatus
            job={job}
            queueEntry={queueEntry}
            hoursBeginAt={hoursBeginAt}
            onOpenSettings={onOpenSettings}
          />
          <JobSeedingStatus job={job} />

          {actionError && actionError.status === job.status && (
            <p className="mt-1 text-xs font-medium text-destructive" role="alert">
              {actionError.text}
            </p>
          )}

          {detailsOpen && (
            <JobDetails
              job={job}
              capabilities={capabilities}
              categoryName={categoryName}
              onJobUpdated={onJobUpdated}
            />
          )}
          <div className="mt-2 flex justify-end">
            <button
              type="button"
              className="inline-flex h-7 shrink-0 items-center gap-1 rounded-md px-1.5 text-xs text-muted-foreground transition hover:bg-surface-2 hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary"
              onClick={() => setDetailsOpen((prev) => !prev)}
              aria-expanded={detailsOpen}
              aria-label={detailsOpen ? 'Hide details' : 'Show details'}
            >
              {detailsOpen ? (
                <ChevronUp className="size-3.5" aria-hidden="true" />
              ) : (
                <ChevronDown className="size-3.5" aria-hidden="true" />
              )}
              <span className="hidden sm:inline">{detailsOpen ? 'Hide details' : 'Details'}</span>
            </button>
          </div>
        </div>
      </div>
    </li>
  );
}

/** The queue snapshot is a new object after every reload; the card uses only these two values of it. */
function sameCard(
  { queueEntry: entryBefore, ...before }: Readonly<JobCardProps>,
  { queueEntry: entryAfter, ...after }: Readonly<JobCardProps>,
): boolean {
  const names = new Set([...Object.keys(before), ...Object.keys(after)]) as Set<keyof typeof before>;
  return (
    entryBefore?.position === entryAfter?.position &&
    entryBefore?.waitingReason === entryAfter?.waitingReason &&
    [...names].every((name) => Object.is(before[name], after[name]))
  );
}

export const JobCard = memo(JobCardView, sameCard);
