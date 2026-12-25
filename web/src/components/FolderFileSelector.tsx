import { memo, useEffect, useMemo, useState } from 'react';
import { File, Folder, LoaderCircle, X } from 'lucide-react';
import { listSharedFolder } from '../api';
import { errorText } from '../downloadUi';
import { useDialogFocus } from '../hooks/useDialogFocus';
import type { SharedFile, SharedFolder } from '../types';

interface FolderFileSelectorProps {
  /** The link of the folder. */
  source: string;
  onStart: (files: SharedFile[]) => void;
  onClose: () => void;
}

const count = (n: number, one: string, many = `${one}s`) => `${n} ${n === 1 ? one : many}`;

interface FileRowProps {
  file: SharedFile;
  index: number;
  selected: boolean;
  onToggle: (index: number) => void;
}

// A folder can hold thousands of files: a click draws only the row that changed.
const FileRow = memo(function FileRow({ file, index, selected, onToggle }: FileRowProps) {
  return (
    <li>
      <label className="flex min-w-0 cursor-pointer items-center gap-2 px-3 py-1.5 text-sm hover:bg-surface-2/70">
        <input type="checkbox" checked={selected} onChange={() => onToggle(index)} />
        <File className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
        <span className="truncate" title={file.name}>
          {file.name}
        </span>
      </label>
    </li>
  );
});

function notes(folder: SharedFolder): string[] {
  const list: string[] = [];
  if (folder.truncated) list.push('This folder is very large, so not all of its files are listed.');
  if (folder.unread > 0) {
    list.push(`${count(folder.unread, 'folder')} in it could not be read, so files may be missing from this list.`);
  }
  if (folder.documents > 0) {
    list.push(
      `${count(folder.documents, 'Google document is', 'Google documents are')} left out. Open the folder in your browser and use File > Download there.`,
    );
  }
  return list;
}

/** Shows the files of a folder that is shared on Google Drive and lets the user choose which ones to download. */
export function FolderFileSelector({ source, onStart, onClose }: FolderFileSelectorProps) {
  const [folder, setFolder] = useState<SharedFolder | null>(null);
  const [error, setError] = useState('');
  const [selected, setSelected] = useState<ReadonlySet<number>>(new Set());
  const dialog = useDialogFocus<HTMLElement>(onClose);

  useEffect(() => {
    let active = true;
    listSharedFolder(source)
      .then((result) => {
        if (!active) return;
        setFolder(result);
        setSelected(new Set(result.files.keys()));
      })
      .catch((reason: unknown) => {
        if (active) setError(reason instanceof Error ? errorText(reason.message) : 'The folder could not be read.');
      });
    return () => {
      active = false;
    };
  }, [source]);

  const files = useMemo(() => folder?.files ?? [], [folder]);
  // The files of one folder follow each other.
  const groups = useMemo(() => {
    const result: { path: string; indexes: number[] }[] = [];
    files.forEach((file, index) => {
      const last = result[result.length - 1];
      if (last?.path === file.folder) last.indexes.push(index);
      else result.push({ path: file.folder, indexes: [index] });
    });
    return result;
  }, [files]);

  const [toggle] = useState(() => (index: number) => {
    setSelected((current) => {
      const next = new Set(current);
      if (!next.delete(index)) next.add(index);
      return next;
    });
  });
  const select = (indexes: Iterable<number>, on: boolean) => {
    setSelected((current) => {
      const next = new Set(current);
      for (const index of indexes) {
        if (on) next.add(index);
        else next.delete(index);
      }
      return next;
    });
  };

  const buttonClass = 'h-8 shrink-0 rounded-md border border-border bg-surface-2 px-3 text-xs hover:border-border-strong';

  return (
    <div
      className="fixed inset-0 z-50 grid bg-black/75 sm:place-items-center sm:p-4"
      role="presentation"
      onMouseDown={(event) => {
        if (event.target === event.currentTarget) onClose();
      }}
    >
      <section
        ref={dialog}
        tabIndex={-1}
        className="flex h-[100dvh] w-full flex-col overflow-hidden bg-background outline-none sm:h-auto sm:max-h-[86vh] sm:max-w-3xl sm:rounded-lg sm:border sm:border-border"
        role="dialog"
        aria-modal="true"
        aria-labelledby="folder-selector-title"
      >
        <header className="flex shrink-0 items-start gap-3 border-b border-border px-4 py-3">
          <span className="grid size-10 shrink-0 place-items-center rounded-md border border-border bg-surface-2 text-info">
            <Folder className="size-4" aria-hidden="true" />
          </span>
          <div className="min-w-0 flex-1">
            <h2 id="folder-selector-title" className="truncate text-base font-semibold">
              {folder?.name ?? 'Google Drive folder'}
            </h2>
            <p className="text-xs text-muted-foreground">
              {folder ? `${count(files.length, 'file')} · ${selected.size} selected` : 'Shared on Google Drive'}
            </p>
          </div>
          <button
            type="button"
            className="grid size-8 place-items-center rounded-md text-muted-foreground hover:bg-surface-2 hover:text-foreground"
            onClick={onClose}
            aria-label="Close file selection"
          >
            <X className="size-4" />
          </button>
        </header>

        {files.length > 0 && (
          <div className="flex shrink-0 items-center gap-2 border-b border-border px-4 py-2">
            <button type="button" className={buttonClass} onClick={() => select(files.keys(), true)}>
              Select all
            </button>
            <button type="button" className={buttonClass} onClick={() => select(files.keys(), false)}>
              Select none
            </button>
          </div>
        )}

        <div className="scrollbar-thin min-h-0 flex-1 space-y-3 overflow-y-auto p-3">
          {error && (
            <p className="rounded-md border border-destructive/40 bg-destructive/10 px-3 py-2 text-sm text-destructive" role="alert">
              {error}
            </p>
          )}
          {!folder && !error && (
            <p className="flex min-h-48 items-center justify-center gap-2 text-sm text-muted-foreground" role="status">
              <LoaderCircle className="size-4 animate-spin" aria-hidden="true" /> Reading the folder…
            </p>
          )}
          {folder && files.length === 0 && (
            <p className="py-8 text-center text-sm text-muted-foreground">There are no files to download in this folder.</p>
          )}
          {folder &&
            notes(folder).map((note) => (
              <p key={note} className="text-xs text-muted-foreground">
                {note}
              </p>
            ))}
          {groups.map(({ path, indexes }, position) => {
            const chosen = indexes.filter((index) => selected.has(index)).length;
            return (
              <section key={position} className="overflow-hidden rounded-lg border border-border bg-surface">
                <label className="flex min-w-0 cursor-pointer items-center gap-2 bg-surface-2 px-3 py-2 text-xs font-medium text-muted-foreground">
                  <input
                    type="checkbox"
                    aria-label={`Select every file in ${path}`}
                    ref={(box) => {
                      if (box) box.indeterminate = chosen > 0 && chosen < indexes.length;
                    }}
                    checked={chosen === indexes.length}
                    onChange={(event) => select(indexes, event.target.checked)}
                  />
                  <span className="truncate" title={path}>
                    {path}
                  </span>
                  <span className="num ml-auto shrink-0">
                    {chosen} / {indexes.length}
                  </span>
                </label>
                <ul className="divide-y divide-border">
                  {indexes.map((index) => (
                    <FileRow key={index} file={files[index]} index={index} selected={selected.has(index)} onToggle={toggle} />
                  ))}
                </ul>
              </section>
            );
          })}
        </div>

        <footer className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-t border-border px-4 py-3">
          <p className="min-w-0 truncate text-xs text-muted-foreground">
            {files.length > 0 && `They are saved in a folder named "${folder?.name}".`}
          </p>
          <div className="flex gap-2">
            <button type="button" className="h-9 rounded-md border border-border bg-surface-2 px-4 text-sm hover:border-border-strong" onClick={onClose}>
              {files.length > 0 || !(folder || error) ? 'Cancel' : 'Close'}
            </button>
            {files.length > 0 && (
              <button
                type="button"
                className="h-9 rounded-md bg-primary px-4 text-sm font-medium text-primary-foreground hover:brightness-110 disabled:opacity-50"
                onClick={() => onStart(files.filter((_, index) => selected.has(index)))}
                disabled={selected.size === 0}
              >
                Download {count(selected.size, 'file')}
              </button>
            )}
          </div>
        </footer>
      </section>
    </div>
  );
}
