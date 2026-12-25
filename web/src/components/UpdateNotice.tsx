import { useEffect, useState } from 'react';
import { getAppUpdateStatus, hasAppUpdates, type AppUpdateStatus } from '../api';

/** The first automatic check runs shortly after the start; this reads its result. */
const FIRST_READ_AGAIN_MS = 90_000;
const READ_AGAIN_MS = 30 * 60_000;

interface UpdateNoticeProps {
  /** The state is read again when the settings close, because the update can be handled there. */
  settingsOpen: boolean;
  onViewUpdate: () => void;
}

/** Tells the user about a new version. Problems with updates are only shown in Settings > About. */
export function UpdateNotice({ settingsOpen, onViewUpdate }: UpdateNoticeProps) {
  const [status, setStatus] = useState<AppUpdateStatus | null>(null);
  const [postponedVersion, setPostponedVersion] = useState<string | null>(null);
  const supported = hasAppUpdates();

  useEffect(() => {
    if (!supported) return;
    let stopped = false;
    const read = () => {
      getAppUpdateStatus()
        .then((next) => {
          if (!stopped) setStatus(next);
        })
        .catch(() => undefined);
    };
    read();
    const first = setTimeout(read, FIRST_READ_AGAIN_MS);
    const regular = setInterval(read, READ_AGAIN_MS);
    window.addEventListener('focus', read);
    return () => {
      stopped = true;
      clearTimeout(first);
      clearInterval(regular);
      window.removeEventListener('focus', read);
    };
  }, [supported, settingsOpen]);

  const version = status?.availableVersion;
  if (!version || version === postponedVersion || (status.state !== 'available' && status.state !== 'ready')) return null;

  return (
    <div
      className="mb-3 flex flex-wrap items-center justify-between gap-x-4 gap-y-2 rounded-lg border border-info/40 bg-info/10 px-3 py-2 text-sm"
      data-testid="update-notice"
    >
      <p role="status">
        GoDownloader {version} is {status.state === 'ready' ? 'ready to install' : 'available'}.
      </p>
      <div className="flex gap-2">
        <button
          type="button"
          className="h-8 rounded-md bg-primary px-3 text-sm font-medium text-primary-foreground hover:bg-primary/90"
          onClick={onViewUpdate}
        >
          View update
        </button>
        <button
          type="button"
          className="h-8 rounded-md border border-border bg-surface-2 px-3 text-sm hover:border-border-strong"
          onClick={() => setPostponedVersion(version)}
        >
          Later
        </button>
      </div>
    </div>
  );
}
