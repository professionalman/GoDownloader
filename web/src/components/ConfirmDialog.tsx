import { useId, useRef } from 'react';
import { useDialogFocus } from '../hooks/useDialogFocus';
import { cx } from '../downloadUi';

export interface ConfirmAction {
  label: string;
  onClick: () => void;
  danger?: boolean;
  disabled?: boolean;
}

interface ConfirmDialogProps {
  title: string;
  message?: string;
  /** The button that changes nothing. It has the focus first and also stands for Escape. */
  closeLabel: string;
  actions: ConfirmAction[];
  onClose: () => void;
}

/** Asks before something is lost. Every action closes the dialog itself through its handler. */
export function ConfirmDialog({ title, message, closeLabel, actions, onClose }: ConfirmDialogProps) {
  const id = useId();
  const closeButton = useRef<HTMLButtonElement>(null);
  const dialog = useDialogFocus<HTMLDivElement>(onClose, closeButton);

  return (
    <div
      className="fixed inset-0 z-[1100] flex items-center justify-center bg-black/60 p-4"
      onMouseDown={(event) => {
        if (event.target === event.currentTarget) onClose();
      }}
    >
      <div
        ref={dialog}
        className="max-h-full w-full max-w-md overflow-y-auto rounded-xl border border-border bg-surface p-6 shadow-2xl outline-none"
        role="alertdialog"
        aria-modal="true"
        aria-labelledby={`${id}-title`}
        aria-describedby={message ? `${id}-message` : undefined}
        tabIndex={-1}
      >
        <h2 id={`${id}-title`} className="text-base font-semibold text-foreground">
          {title}
        </h2>
        {message && (
          <p id={`${id}-message`} className="mt-2 text-sm text-muted-foreground">
            {message}
          </p>
        )}
        <div className="mt-5 flex flex-wrap justify-end gap-2">
          <button
            ref={closeButton}
            type="button"
            className="rounded-md border border-border bg-surface-2 px-4 py-2 text-sm font-medium text-foreground hover:border-border-strong"
            onClick={onClose}
          >
            {closeLabel}
          </button>
          {actions.map((action) => (
            <button
              key={action.label}
              type="button"
              className={cx(
                'rounded-md px-4 py-2 text-sm font-medium disabled:opacity-50',
                action.danger
                  ? 'bg-destructive text-primary-foreground hover:bg-destructive/90'
                  : 'border border-border bg-surface-2 text-foreground hover:border-border-strong',
              )}
              disabled={action.disabled}
              onClick={action.onClick}
            >
              {action.label}
            </button>
          ))}
        </div>
      </div>
    </div>
  );
}
