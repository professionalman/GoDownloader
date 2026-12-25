import { useState } from 'react';
import { fireEvent, render, screen } from '@testing-library/react';
import { describe, expect, it, vi } from 'vitest';
import { ConfirmDialog } from '../components/ConfirmDialog';
import { useDialogFocus } from './useDialogFocus';

function Dialog({ onClose, children }: { onClose: () => void; children?: React.ReactNode }) {
  const ref = useDialogFocus<HTMLDivElement>(onClose);
  return (
    <div ref={ref} role="dialog" tabIndex={-1}>
      <button>First</button>
      <button disabled>Off</button>
      <button tabIndex={-1}>Skipped</button>
      <button>Last</button>
      {children}
    </div>
  );
}

function Page({ onClose }: { onClose: () => void }) {
  const [open, setOpen] = useState(false);
  const [asking, setAsking] = useState(false);
  return (
    <>
      <button onClick={() => setOpen(true)}>Open</button>
      {open && (
        <Dialog onClose={() => { onClose(); setOpen(false); }}>
          <button onClick={() => setAsking(true)}>Ask</button>
          {asking && <ConfirmDialog title="Sure?" closeLabel="No" actions={[]} onClose={() => setAsking(false)} />}
        </Dialog>
      )}
    </>
  );
}

const tab = (shiftKey = false) => fireEvent.keyDown(document.activeElement!, { key: 'Tab', shiftKey });
const button = (name: string) => screen.getByRole('button', { name });

function openPage() {
  const onClose = vi.fn();
  render(<Page onClose={onClose} />);
  button('Open').focus();
  fireEvent.click(button('Open'));
  return onClose;
}

describe('useDialogFocus', () => {
  it('starts inside the dialog, keeps Tab inside and gives the focus back', () => {
    const onClose = openPage();
    expect(screen.getByRole('dialog')).toHaveFocus();
    tab();
    expect(button('First')).toHaveFocus();
    tab(true);
    expect(button('Ask')).toHaveFocus();
    tab();
    expect(button('First')).toHaveFocus();
    button('Open').focus();
    tab();
    expect(button('First')).toHaveFocus();

    fireEvent.keyDown(window, { key: 'Escape' });
    expect(onClose).toHaveBeenCalledTimes(1);
    expect(button('Open')).toHaveFocus();
  });

  it('closes only the dialog on top with one Escape', () => {
    const onClose = openPage();
    button('Ask').focus();
    fireEvent.click(button('Ask'));
    expect(button('No')).toHaveFocus();
    fireEvent.keyDown(document.activeElement!, { key: 'Escape' });
    expect(screen.queryByRole('alertdialog')).toBeNull();
    expect(onClose).not.toHaveBeenCalled();
    expect(button('Ask')).toHaveFocus();
    fireEvent.keyDown(document.activeElement!, { key: 'Escape' });
    expect(onClose).toHaveBeenCalledTimes(1);
  });
});
