import { useState, useRef, useEffect } from 'react';
import { Check, Copy, MoreVertical } from 'lucide-react';
import type { Job } from '../../types';
import { canReplaceLink } from '../../jobState';

interface JobActionsMenuProps {
  job: Job;
  detailsOpen: boolean;
  onToggleDetails: () => void;
  onCancel?: (id: string) => void;
  onRetry?: (id: string) => void;
  /** Asks for another link to the same file. */
  onNewLink?: (id: string) => void;
  onDelete?: (id: string) => void;
  onOpenFolder?: () => void;
  onShowFile?: (id: string) => void;
  onAction: (actionFn?: (id: string) => void) => void;
}

export function JobActionsMenu({
  job,
  detailsOpen,
  onToggleDetails,
  onCancel,
  onRetry,
  onNewLink,
  onDelete,
  onOpenFolder,
  onShowFile,
  onAction,
}: JobActionsMenuProps) {
  const [open, setOpen] = useState(false);
  const [copied, setCopied] = useState(false);
  const menuRef = useRef<HTMLDivElement>(null);
  const itemsRef = useRef<HTMLDivElement>(null);
  const triggerRef = useRef<HTMLButtonElement>(null);

  const isCompleted = job.status === 'completed';
  const isCancelled = job.status === 'cancelled';
  const isFailed = job.status === 'failed';
  const isSeeding = job.status === 'seeding';
  const isTerminal = isCompleted || isCancelled || isFailed;

  const enabledItems = () =>
    Array.from(itemsRef.current?.querySelectorAll<HTMLButtonElement>('[role="menuitem"]:enabled') ?? []);

  const closeMenu = () => {
    setOpen(false);
    triggerRef.current?.focus();
  };

  // Handle outside click & Escape key
  useEffect(() => {
    if (!open) return;
    enabledItems()[0]?.focus();

    const handleOutsideClick = (e: MouseEvent | PointerEvent) => {
      if (menuRef.current && !menuRef.current.contains(e.target as Node)) {
        setOpen(false);
      }
    };

    const handleKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') closeMenu();
    };

    document.addEventListener('mousedown', handleOutsideClick);
    document.addEventListener('keydown', handleKeyDown);

    return () => {
      document.removeEventListener('mousedown', handleOutsideClick);
      document.removeEventListener('keydown', handleKeyDown);
    };
  }, [open]);

  const handleMenuKeyDown = (e: React.KeyboardEvent) => {
    const items = enabledItems();
    const current = items.indexOf(document.activeElement as HTMLButtonElement);
    const targets: Record<string, number> = {
      ArrowDown: (current + 1) % items.length,
      ArrowUp: (current <= 0 ? items.length : current) - 1,
      Home: 0,
      End: items.length - 1,
    };
    const target = targets[e.key];
    if (target === undefined) return;
    e.preventDefault();
    items[target]?.focus();
  };

  const handleCopySource = async () => {
    try {
      await navigator.clipboard.writeText(job.source);
      setCopied(true);
      setTimeout(() => setCopied(false), 2000);
    } catch {
      // Ignore clipboard error
    }
  };

  return (
    <div
      className="relative"
      ref={menuRef}
      onBlur={(e) => {
        // Tab left the menu.
        if (e.relatedTarget && !e.currentTarget.contains(e.relatedTarget)) setOpen(false);
      }}
    >
      <button
        ref={triggerRef}
        type="button"
        className="grid size-8 place-items-center rounded-md text-muted-foreground hover:bg-surface-2 hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary"
        onClick={() => setOpen((prev) => !prev)}
        aria-label="More actions"
        aria-expanded={open}
        aria-haspopup="menu"
      >
        <MoreVertical className="size-4" aria-hidden="true" />
      </button>

      {open && (
        <div
          ref={itemsRef}
          onKeyDown={handleMenuKeyDown}
          role="menu"
          aria-label="Job options"
          className="absolute right-0 top-full z-20 mt-1 min-w-[160px] rounded-md border border-border bg-surface-2 py-1 shadow-lg focus-visible:outline-none"
        >
          {onCancel && !isTerminal && !isSeeding && (
            <button
              type="button"
              role="menuitem"
              className="flex w-full items-center gap-2 px-3 py-1.5 text-left text-xs text-destructive hover:bg-surface focus-visible:bg-surface focus-visible:outline-none"
              onClick={() => {
                closeMenu();
                onAction(onCancel);
              }}
            >
              Cancel
            </button>
          )}

          {onRetry && isFailed && (
            <button
              type="button"
              role="menuitem"
              className="flex w-full items-center gap-2 px-3 py-1.5 text-left text-xs text-foreground hover:bg-surface focus-visible:bg-surface focus-visible:outline-none"
              onClick={() => {
                closeMenu();
                onAction(onRetry);
              }}
            >
              Retry
            </button>
          )}

          {onNewLink && canReplaceLink(job) && (
            <button
              type="button"
              role="menuitem"
              className="flex w-full items-center gap-2 px-3 py-1.5 text-left text-xs text-foreground hover:bg-surface focus-visible:bg-surface focus-visible:outline-none"
              onClick={() => {
                closeMenu();
                onNewLink(job.id);
              }}
            >
              Use a new link
            </button>
          )}

          {onDelete && (
            isTerminal ? (
              <button
                type="button"
                role="menuitem"
                className="flex w-full items-center gap-2 px-3 py-1.5 text-left text-xs text-destructive hover:bg-surface focus-visible:bg-surface focus-visible:outline-none"
                onClick={() => {
                  closeMenu();
                  onDelete(job.id);
                }}
              >
                Delete
              </button>
            ) : (
              <button
                type="button"
                role="menuitem"
                disabled
                title={isSeeding ? 'Stop seeding first' : 'Cancel the download first'}
                className="flex w-full items-center justify-between gap-2 px-3 py-1.5 text-left text-xs text-muted-foreground/50 opacity-50 cursor-not-allowed"
              >
                <span>Delete</span>
                <span className="text-[10px] text-muted-foreground">{isSeeding ? 'Stop seeding first' : 'Cancel first'}</span>
              </button>
            )
          )}

          {/* With onShowFile the card itself leads to the right folder; the default one can be another. */}
          {onOpenFolder && !onShowFile && (isCompleted || isSeeding) && (
            <button
              type="button"
              role="menuitem"
              className="flex w-full items-center gap-2 px-3 py-1.5 text-left text-xs text-foreground hover:bg-surface focus-visible:bg-surface focus-visible:outline-none"
              onClick={() => {
                closeMenu();
                onAction(onOpenFolder);
              }}
            >
              Open downloads folder
            </button>
          )}

          <button
            type="button"
            role="menuitem"
            className="flex w-full items-center gap-2 px-3 py-1.5 text-left text-xs text-foreground hover:bg-surface focus-visible:bg-surface focus-visible:outline-none"
            onClick={handleCopySource}
          >
            {copied ? <Check className="size-3" /> : <Copy className="size-3" />}
            {copied ? 'Copied URL' : 'Copy source URL'}
          </button>

          <button
            type="button"
            role="menuitem"
            className="flex w-full items-center gap-2 px-3 py-1.5 text-left text-xs text-foreground hover:bg-surface focus-visible:bg-surface focus-visible:outline-none"
            onClick={() => {
              closeMenu();
              onToggleDetails();
            }}
          >
            {detailsOpen ? 'Hide details' : 'Show details'}
          </button>
        </div>
      )}
    </div>
  );
}
