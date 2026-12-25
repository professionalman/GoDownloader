import { useCallback, useEffect, useState } from 'react';
import {
  checkAppUpdate,
  downloadAppUpdate,
  getAppUpdateStatus,
  hasAppUpdates,
  installAppUpdate,
  type AppUpdateStatus,
} from '../api';

function mib(n?: number): string {
  return `${((n ?? 0) / (1 << 20)).toFixed(1)} MB`;
}

/** Settings > About: application version and signed self-updates (desktop only; installing needs a click). */
export function UpdatePanel() {
  const [status, setStatus] = useState<AppUpdateStatus | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const supported = hasAppUpdates();

  const run = useCallback(async (op: () => Promise<AppUpdateStatus>) => {
    setBusy(true);
    setError('');
    try {
      setStatus(await op());
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
      // The buttons must fit what is possible now, not what was tried.
      await getAppUpdateStatus().then(setStatus).catch(() => {});
    } finally {
      setBusy(false);
    }
  }, []);

  useEffect(() => {
    if (supported) void run(getAppUpdateStatus);
  }, [run, supported]);

  // Show download progress while the installer is fetched.
  useEffect(() => {
    if (status?.state !== 'downloading') return;
    const timer = setInterval(() => {
      void getAppUpdateStatus().then(setStatus).catch(() => {});
    }, 1000);
    return () => clearInterval(timer);
  }, [status?.state]);

  if (!supported) return null;

  const download = () => {
    setStatus((s) => (s ? { ...s, state: 'downloading', downloaded: 0, total: 0, error: undefined } : s));
    void run(downloadAppUpdate);
  };

  const install = () =>
    run(async () => {
      await installAppUpdate();
      return { ...status!, state: 'installing', error: undefined };
    });

  const s = status;
  const last = s?.lastResult;
  const canCheck = s && !['unsupported', 'installing', 'downloading', 'ready'].includes(s.state);
  return (
    <section className="space-y-2 rounded-md border border-border p-3" data-testid="update-panel">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="text-sm">
          <span className="font-medium">GoDownloader {s?.currentVersion ?? ''}</span>
          {s?.state === 'up_to_date' && <span className="ml-2 text-muted-foreground">You have the latest version.</span>}
          {s?.state === 'checking' && <span className="ml-2 text-muted-foreground">Checking for updates…</span>}
          {(s?.state === 'available' || s?.state === 'downloading' || s?.state === 'ready') && (
            <span className="ml-2 font-medium text-primary">Version {s.availableVersion} is available.</span>
          )}
          {s?.state === 'installing' && <span className="ml-2 text-muted-foreground">Installing; GoDownloader restarts by itself…</span>}
        </div>
        <div className="flex gap-2">
          {canCheck && (
            <button type="button" className="btn btn-secondary" disabled={busy} onClick={() => void run(checkAppUpdate)}>Check for updates</button>
          )}
          {s?.state === 'available' && (
            <button type="button" className="btn btn-primary" disabled={busy} onClick={download}>Download update</button>
          )}
          {s?.state === 'ready' && (
            <button type="button" className="btn btn-primary" disabled={busy} onClick={() => void install()}>Install and restart</button>
          )}
        </div>
      </div>
      {s?.state === 'unsupported' && <p className="text-xs text-muted-foreground">{s.reason}</p>}
      {s?.state === 'downloading' && (
        <p className="text-xs text-muted-foreground">
          <span role="status">Downloading…</span>
          {(s.total ?? 0) > 0 && <span className="num"> {mib(s.downloaded)} of {mib(s.total)}</span>}
        </p>
      )}
      {s?.state === 'ready' && (
        <p className="text-xs text-muted-foreground">
          The update is downloaded and verified. GoDownloader closes and starts again. File downloads continue where they stopped; video downloads start again from the beginning.
        </p>
      )}
      {s?.notes && (s.state === 'available' || s.state === 'ready') && <p className="whitespace-pre-wrap text-xs">{s.notes}</p>}
      {(error || s?.error) && (
        <p className="text-xs text-destructive" role="alert">{error || s?.error}</p>
      )}
      {last && (
        <p className="text-xs text-muted-foreground" data-testid="update-last-result">
          {last.outcome === 'updated' && `Updated from ${last.from} to ${last.to}.`}
          {last.outcome === 'rolled_back' && `The update to ${last.to} did not succeed (${last.reason}); version ${last.from} was restored.`}
          {last.outcome === 'failed' && `The update to ${last.to} was not installed: ${last.reason}.`}
        </p>
      )}
    </section>
  );
}
