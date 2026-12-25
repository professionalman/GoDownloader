import { useState } from 'react';
import { hasDesktopFiles, pickFolder } from '../api';

interface FolderInputProps {
  /** Names the field for screen readers, also in the name of the button. */
  label: string;
  value: string;
  onChange: (folder: string) => void;
  id?: string;
  placeholder?: string;
  disabled?: boolean;
  className: string;
}

/** A folder path that can be typed or, in the desktop application, chosen in the Windows folder dialog. */
export function FolderInput({ label, value, onChange, id, placeholder, disabled, className }: FolderInputProps) {
  const [picking, setPicking] = useState(false);
  const [error, setError] = useState('');

  const browse = async () => {
    setPicking(true);
    setError('');
    try {
      const folder = await pickFolder(value);
      if (folder) onChange(folder);
    } catch (err: unknown) {
      setError(err instanceof Error && err.message ? err.message : 'The folder could not be chosen. Type its path instead.');
    } finally {
      setPicking(false);
    }
  };

  return (
    <div className="min-w-0 space-y-1.5">
      <div className="flex gap-2">
        <input
          id={id}
          aria-label={label}
          className={className}
          placeholder={placeholder}
          value={value}
          onChange={(event) => onChange(event.target.value)}
          disabled={disabled}
        />
        {hasDesktopFiles() && (
          <button
            type="button"
            className="h-9 shrink-0 rounded-md border border-border bg-surface-2 px-3 text-sm text-foreground hover:border-border-strong disabled:cursor-not-allowed disabled:opacity-55"
            aria-label={`Browse... ${label}`}
            onClick={() => void browse()}
            disabled={disabled || picking}
          >
            Browse...
          </button>
        )}
      </div>
      {error && (
        <p className="text-xs text-destructive" role="alert">
          {error}
        </p>
      )}
    </div>
  );
}
