import type { Job } from '../../types';
import type { SettingsSection } from '../../settingsSections';
import { cx, errorText } from '../../downloadUi';
import { failureAction } from '../../failureActions';

interface JobMessageProps {
  job: Job;
  /** Shown when the job itself carries no text. */
  fallback?: string;
  onOpenSettings?: (section: SettingsSection) => void;
}

/** Why a download failed, or what it is waiting for, with a button to the settings that help. */
export function JobMessage({ job, fallback, onOpenSettings }: JobMessageProps) {
  const text = job.error ? errorText(job.error) : fallback;
  if (!text) return null;

  const failed = job.status === 'failed';
  const action = onOpenSettings && failureAction(text);

  return (
    <div className="mt-1 flex flex-wrap items-center gap-x-3 gap-y-1 text-xs">
      <p
        className={cx('min-w-0 break-words', failed ? 'font-medium text-destructive' : 'text-info')}
        role={failed ? 'alert' : 'status'}
      >
        {text}
      </p>
      {action && (
        <button
          type="button"
          className="h-7 shrink-0 rounded-md border border-border bg-surface-2 px-2.5 font-medium text-foreground hover:border-border-strong"
          onClick={() => onOpenSettings(action.section)}
        >
          {action.label}
        </button>
      )}
    </div>
  );
}
