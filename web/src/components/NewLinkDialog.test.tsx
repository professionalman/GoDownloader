import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, vi } from 'vitest';
import type { Job } from '../types';
import { NewLinkDialog } from './NewLinkDialog';

const job = { id: 'j1', name: 'ubuntu.iso', type: 'download', engine: 'native_http', status: 'failed', completedBytes: 5 * 1024 * 1024 } as Job;

function open(onConfirm: (id: string, link: string) => Promise<void>, overrides: Partial<Job> = {}) {
  const onClose = vi.fn();
  render(<NewLinkDialog job={{ ...job, ...overrides }} onConfirm={onConfirm} onClose={onClose} />);
  return { onClose, input: screen.getByRole('textbox', { name: 'New link' }), go: screen.getByRole('button', { name: 'Continue download' }) };
}

describe('NewLinkDialog', () => {
  it('says for which file the link is, and that nothing is lost', () => {
    const { input } = open(vi.fn());
    expect(screen.getByRole('dialog', { name: 'Use a new link' })).toHaveAccessibleDescription(
      'The links of some websites work only for a while. Open the page of this file again, copy its download link, and paste it here. The 5.0 MiB already downloaded are kept.',
    );
    expect(screen.getByText('ubuntu.iso')).toBeInTheDocument();
    expect(input).toHaveFocus();
  });

  it('does not speak of a part that is not there', () => {
    open(vi.fn(), { completedBytes: 0 });
    expect(screen.queryByText(/already downloaded/)).not.toBeInTheDocument();
  });

  it('sends the link once, without spaces around it, and closes', async () => {
    let done = () => {};
    const onConfirm = vi.fn(() => new Promise<void>((resolve) => { done = resolve; }));
    const { onClose, input, go } = open(onConfirm);
    expect(go).toBeDisabled();
    await userEvent.type(input, '   ');
    expect(go).toBeDisabled();
    await userEvent.type(input, 'https://example.com/new.iso?token=2 ');
    await userEvent.type(input, '{Enter}');
    expect(onConfirm.mock.calls).toEqual([['j1', 'https://example.com/new.iso?token=2']]);

    // Nothing closes it or sends the link again while it is on its way.
    fireEvent.submit(input);
    await userEvent.keyboard('{Escape}');
    expect(go).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Cancel' })).toBeDisabled();
    expect(onConfirm).toHaveBeenCalledTimes(1);
    expect(onClose).not.toHaveBeenCalled();

    done();
    await waitFor(() => expect(onClose).toHaveBeenCalledTimes(1));
  });

  it('stays open with the reason when the link cannot be used', async () => {
    const onConfirm = vi.fn().mockRejectedValueOnce(new Error('This link leads to a folder, not to a file.')).mockRejectedValueOnce('x').mockResolvedValue(undefined);
    const { onClose, input, go } = open(onConfirm);
    await userEvent.type(input, 'ftp://example.com/');
    await userEvent.click(go);
    expect(await screen.findByRole('alert')).toHaveTextContent('This link leads to a folder, not to a file.');
    expect(input).toHaveValue('ftp://example.com/');
    await userEvent.click(go);
    expect(await screen.findByText('The new link could not be used. Try again.')).toBeInTheDocument();
    expect(onClose).not.toHaveBeenCalled();
    await userEvent.click(go);
    await waitFor(() => expect(onClose).toHaveBeenCalledTimes(1));
  });

  it('can be closed without a link', async () => {
    const { onClose } = open(vi.fn());
    await userEvent.click(screen.getByRole('button', { name: 'Cancel' }));
    await userEvent.keyboard('{Escape}');
    expect(onClose).toHaveBeenCalledTimes(2);
  });
});
