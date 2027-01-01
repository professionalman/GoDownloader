import type { Job, QueuedJob } from '../types';
import type { SettingsSection } from '../settingsSections';
import { JobCard } from './JobCard';

interface JobListProps {
  jobs: Job[];
  /** Cards that are not shown now but keep what the user does in their details. */
  hiddenJobs: Job[];
  onDetailsOpen: (id: string, open: boolean) => void;
  selectedIds: Set<string>;
  queueByJobId: ReadonlyMap<string, QueuedJob>;
  hoursBeginAt?: string;
  categoryNames?: ReadonlyMap<string, string>;
  onToggleSelect: (id: string) => void;
  onRunNow?: (id: string) => void;
  onCancel: (id: string) => void;
  onPause: (id: string) => void;
  onResume: (id: string) => void;
  onRetry: (id: string) => void;
  onNewLink?: (id: string) => void;
  onDelete?: (id: string) => void;
  onOpenFolder: () => void;
  onShowFile?: (id: string) => void;
  onSelectFormat: (id: string) => void;
  onSelectTorrentFiles: (id: string) => void;
  onStopSeeding: (id: string) => void;
  onJobUpdated: (job: Job) => void;
  onOpenSettings?: (section: SettingsSection) => void;
}

/** The handlers go to the cards unchanged, so that a card is only drawn again when its own download changes. */
export function JobList(props: JobListProps) {
  return (
    <ul className="space-y-2.5" hidden={props.jobs.length === 0}>
      {[...props.jobs, ...props.hiddenJobs].map((job, index) => (
        <JobCard
          key={job.id}
          job={job}
          hidden={index >= props.jobs.length}
          onDetailsOpen={props.onDetailsOpen}
          queueEntry={props.queueByJobId.get(job.id)}
          hoursBeginAt={props.hoursBeginAt}
          categoryName={job.categoryId ? props.categoryNames?.get(job.categoryId) : undefined}
          selected={props.selectedIds.has(job.id)}
          onToggleSelect={props.onToggleSelect}
          onRunNow={props.onRunNow}
          onCancel={props.onCancel}
          onPause={props.onPause}
          onResume={props.onResume}
          onRetry={props.onRetry}
          onNewLink={props.onNewLink}
          onDelete={props.onDelete}
          onOpenFolder={props.onOpenFolder}
          onShowFile={props.onShowFile}
          onSelectFormat={props.onSelectFormat}
          onSelectTorrentFiles={props.onSelectTorrentFiles}
          onStopSeeding={props.onStopSeeding}
          onJobUpdated={props.onJobUpdated}
          onOpenSettings={props.onOpenSettings}
        />
      ))}
    </ul>
  );
}
