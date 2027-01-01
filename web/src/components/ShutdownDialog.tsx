import { useState } from 'react';
import { ConfirmDialog } from './ConfirmDialog';

interface ShutdownDialogProps {
  secondsLeft: number;
  onCancel: () => void;
  onShutDownNow: () => void;
}

/** Warns before the PC shuts down because all downloads are finished. This is the last chance to stop it. */
export function ShutdownDialog({ secondsLeft, onCancel, onShutDownNow }: ShutdownDialogProps) {
  const [confirmed, setConfirmed] = useState(false);

  return (
    <ConfirmDialog
      title="All downloads are finished."
      message={`The PC shuts down in ${secondsLeft} ${secondsLeft === 1 ? 'second' : 'seconds'}.`}
      closeLabel="Cancel"
      actions={[
        {
          label: 'Shut down now',
          disabled: confirmed,
          onClick: () => {
            setConfirmed(true);
            onShutDownNow();
          },
        },
      ]}
      onClose={onCancel}
    />
  );
}
