import React from 'react';
import type { RecoverySummary, RecoveryIssueKind } from '../types';

export interface RecoveryBannerProps {
  summary: RecoverySummary;
  onDismiss: () => void;
}

const ISSUE_MESSAGES: Record<RecoveryIssueKind, string> = {
  interrupted_media: 'A video download was interrupted. Choose Retry on it.',
  finalization_failed: 'A finished download could not be saved in its folder. Choose Retry on it.',
  engine_unavailable: 'A download could not continue because the program that loads it is not available.',
  external_state_unrecoverable: 'A download could not continue where it stopped. Choose Retry on it.',
  torrent_metadata_unrecoverable: 'The file list of a torrent could not be loaded again. Choose Retry on it.',
};

export function hasRecoveryInterventions(summary?: RecoverySummary | null): boolean {
  if (!summary) return false;
  return formatInterventionMessages(summary).length > 0 || (summary.issues?.length ?? 0) > 0;
}

export function formatInterventionMessages(summary: RecoverySummary): string[] {
  const messages: string[] = [];
  const add = (count: number | undefined, one: string, many: (n: number) => string) => {
    if (count && count > 0) messages.push(count === 1 ? one : many(count));
  };

  add(
    summary.requeuedMediaJobs,
    '1 video download was interrupted and starts again by itself.',
    (n) => `${n} video downloads were interrupted and start again by themselves.`,
  );
  add(
    summary.restartedMediaAnalyses,
    'Loading the details again for 1 video.',
    (n) => `Loading the details again for ${n} videos.`,
  );
  add(
    summary.restartedMetadataAcquisitions,
    'Loading the file list again for 1 torrent.',
    (n) => `Loading the file lists again for ${n} torrents.`,
  );
  add(
    summary.reattachedTransfers,
    '1 download continued in the background.',
    (n) => `${n} downloads continued in the background.`,
  );
  add(
    summary.reconciledFinalizations,
    '1 download was finished after the restart.',
    (n) => `${n} downloads were finished after the restart.`,
  );
  add(
    summary.interruptedMediaJobs,
    '1 video download was interrupted. Choose Retry on it.',
    (n) => `${n} video downloads were interrupted. Choose Retry on them.`,
  );

  return messages;
}

export const RecoveryBanner: React.FC<RecoveryBannerProps> = ({ summary, onDismiss }) => {
  if (!hasRecoveryInterventions(summary)) {
    return null;
  }

  const messages = formatInterventionMessages(summary);
  const issues = summary.issues || [];
  const hasWarning = summary.interruptedMediaJobs > 0 || issues.length > 0;

  // Deduplicate issue messages by kind; exclude kinds already fully represented in aggregate messages
  const displayedIssueKinds = Array.from(
    new Set(
      issues
        .filter((iss) => {
          if (iss.kind === 'interrupted_media' && summary.interruptedMediaJobs > 0) {
            return false;
          }
          return true;
        })
        .map((iss) => iss.kind)
    )
  );

  return (
    <div
      role="status"
      aria-live="polite"
      className={`mb-2.5 flex items-start justify-between gap-3 rounded-md border p-3 text-xs ${
        hasWarning
          ? 'border-warning/40 bg-warning/10 text-warning'
          : 'border-info/40 bg-info/10 text-info'
      }`}
    >
      <div className="flex-1 space-y-1">
        <div className="font-semibold">
          {hasWarning ? 'Some downloads need your attention' : 'Your downloads after the restart'}
        </div>
        {messages.map((msg, idx) => (
          <div key={idx}>{msg}</div>
        ))}
        {displayedIssueKinds.length > 0 && (
          <ul className="list-disc pl-4 space-y-0.5 mt-1">
            {displayedIssueKinds.map((kind) => {
              const text = ISSUE_MESSAGES[kind] || 'A download could not continue after the restart.';
              return <li key={kind}>{text}</li>;
            })}
          </ul>
        )}
      </div>
      <button
        type="button"
        aria-label="Dismiss recovery notice"
        className="text-base font-bold leading-none hover:opacity-80 px-1 py-0.5 cursor-pointer"
        onClick={onDismiss}
      >
        ×
      </button>
    </div>
  );
};
