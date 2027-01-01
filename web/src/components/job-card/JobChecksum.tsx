import { useEffect, useId, useState } from 'react';
import { CheckCircle2, LoaderCircle, TriangleAlert } from 'lucide-react';
import { compareJobChecksum } from '../../api';
import { errorText } from '../../downloadUi';
import type { ChecksumResult } from '../../types';

/** Compares the file of a finished download with a checksum that the user copied from its website. */
export function JobChecksum({ jobId }: { jobId: string }) {
  const id = useId();
  const [text, setText] = useState('');
  const [result, setResult] = useState<ChecksumResult | null>(null);
  const [error, setError] = useState('');
  const [reading, setReading] = useState<AbortController | null>(null);
  useEffect(() => () => reading?.abort(), [reading]); // the details were closed

  const compare = async (event: React.FormEvent | React.KeyboardEvent) => {
    event.preventDefault();
    if (reading || !text.trim()) return;
    const controller = new AbortController();
    setReading(controller);
    setResult(null);
    setError('');
    try {
      setResult(await compareJobChecksum(jobId, text, controller.signal));
    } catch (err: unknown) {
      if (!controller.signal.aborted) {
        setError(err instanceof Error ? errorText(err.message) : 'The file could not be compared. Try again.');
      }
    }
    setReading(null);
  };

  return (
    <form className="space-y-1.5 sm:col-span-2" onSubmit={compare}>
      <label htmlFor={id} className="font-medium text-muted-foreground">
        Compare with the checksum from the website:
      </label>
      <div className="flex items-start gap-2">
        <textarea
          id={id}
          rows={2}
          spellCheck={false}
          placeholder="MD5, SHA-1, SHA-256 or SHA-512"
          className="min-w-0 flex-1 resize-none rounded-md border border-border bg-surface-2 px-2 py-1.5 font-mono text-xs text-foreground outline-none focus:border-primary"
          value={text}
          readOnly={reading !== null}
          onChange={(event) => {
            setText(event.target.value);
            setResult(null);
            setError('');
          }}
          onKeyDown={(event) => {
            if (event.key === 'Enter') void compare(event);
          }}
        />
        <button
          type="submit"
          className="rounded-md border border-border bg-surface-2 px-3 py-1.5 font-medium text-foreground hover:border-border-strong disabled:opacity-50"
          disabled={reading !== null || !text.trim()}
        >
          Compare
        </button>
      </div>

      <div role="status">
        {reading && (
          <p className="flex items-center gap-1.5 text-muted-foreground">
            <LoaderCircle className="size-3.5 animate-spin" aria-hidden="true" />
            Reading the file…
            <button type="button" className="font-medium text-primary hover:underline" onClick={() => reading.abort()}>
              Stop
            </button>
          </p>
        )}
        {result?.matches && (
          <p className="flex items-center gap-1.5 font-medium text-success">
            <CheckCircle2 className="size-3.5 shrink-0" aria-hidden="true" />
            The file has this {result.algorithm} checksum. It arrived unchanged.
          </p>
        )}
        {result && !result.matches && (
          <div className="space-y-1 text-destructive">
            <p className="flex items-center gap-1.5 font-medium">
              <TriangleAlert className="size-3.5 shrink-0" aria-hidden="true" />
              The file has another {result.algorithm} checksum:
            </p>
            <p className="break-all font-mono">{result.checksum}</p>
            <p>It is damaged, or the checksum belongs to another file or version.</p>
          </div>
        )}
      </div>
      {error && (
        <p className="text-destructive" role="alert">
          {error}
        </p>
      )}
    </form>
  );
}
