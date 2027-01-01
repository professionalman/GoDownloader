import { useId, useRef, useState } from 'react';
import { LoaderCircle } from 'lucide-react';
import { errorText, formatBytes } from '../downloadUi';
import { useDialogFocus } from '../hooks/useDialogFocus';
import type { Job } from '../types';

interface NewLinkDialogProps {
  job: Job;
  /** Rejects when the link cannot be used. The dialog then stays open and says why. */
  onConfirm: (jobId: string, link: string) => Promise<void>;
  onClose: () => void;
}

/** Asks for another link to the file of a download, because the old one has expired. */
export function NewLinkDialog({ job, onConfirm, onClose }: NewLinkDialogProps) {
  const id = useId();
  const [link, setLink] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');

  const input = useRef<HTMLInputElement>(null);
  const close = () => {
    if (!busy) onClose();
  };
  const dialog = useDialogFocus<HTMLDivElement>(close, input);

  const handleSubmit = async (event: React.FormEvent) => {
    event.preventDefault();
    if (busy || !link.trim()) return;
    setBusy(true);
    setError('');
    try {
      await onConfirm(job.id, link.trim());
      onClose();
    } catch (err: unknown) {
      setError(err instanceof Error ? errorText(err.message) : 'The new link could not be used. Try again.');
      setBusy(false);
    }
  };

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/60 p-4"
      onMouseDown={(event) => {
        if (event.target === event.currentTarget) close();
      }}
    >
      <div
        ref={dialog}
        className="max-h-full w-full max-w-lg overflow-y-auto rounded-xl border border-border bg-surface p-6 shadow-2xl outline-none"
        role="dialog"
        aria-modal="true"
        aria-labelledby={`${id}-title`}
        aria-describedby={`${id}-text`}
        tabIndex={-1}
      >
        <h2 id={`${id}-title`} className="text-base font-semibold text-foreground">
          Use a new link
        </h2>
        <p className="mt-1 truncate text-sm text-foreground" title={job.name}>
          {job.name}
        </p>
        <p id={`${id}-text`} className="mt-2 text-sm text-muted-foreground">
          The links of some websites work only for a while. Open the page of this file again, copy its download link, and
          paste it here.
          {job.completedBytes > 0 && ` The ${formatBytes(job.completedBytes)} already downloaded are kept.`}
        </p>

        <form onSubmit={handleSubmit} className="mt-4 space-y-4">
          <input
            ref={input}
            type="text"
            inputMode="url"
            autoComplete="off"
            spellCheck={false}
            aria-label="New link"
            aria-invalid={error !== ''}
            placeholder="https://"
            className="h-10 w-full rounded-md border border-border bg-surface-2 px-3 font-mono text-sm text-foreground outline-none focus:border-primary"
            value={link}
            onChange={(event) => setLink(event.target.value)}
          />

          {error && (
            <p className="rounded-md border border-destructive/40 bg-destructive/10 px-3 py-2 text-xs text-destructive" role="alert">
              {error}
            </p>
          )}

          <div className="flex justify-end gap-2">
            <button
              type="button"
              className="rounded-md border border-border bg-surface-2 px-4 py-2 text-sm font-medium text-foreground hover:border-border-strong disabled:opacity-50"
              onClick={close}
              disabled={busy}
            >
              Cancel
            </button>
            <button
              type="submit"
              className="flex items-center gap-1.5 rounded-md bg-primary px-4 py-2 text-sm font-medium text-primary-foreground hover:bg-primary/90 disabled:opacity-50"
              disabled={busy || !link.trim()}
            >
              {busy && <LoaderCircle className="size-3.5 animate-spin" aria-hidden="true" />}
              <span>Continue download</span>
            </button>
          </div>
        </form>
      </div>
    </div>
  );
}
