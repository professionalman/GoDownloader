import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { compareJobChecksum } from '../../api';
import type { ChecksumResult, Job } from '../../types';
import { JobChecksum } from './JobChecksum';
import { JobDetails } from './JobDetails';

vi.mock('../../api', async (original) => ({ ...(await original<typeof import('../../api')>()), compareJobChecksum: vi.fn() }));

const compare = vi.mocked(compareJobChecksum);
const LABEL = 'Compare with the checksum from the website:';
const same: ChecksumResult = { algorithm: 'SHA-256', checksum: 'ba78', matches: true };

beforeEach(() => {
  compare.mockReset();
});

function open() {
  const view = render(<JobChecksum jobId="j1" />);
  return { ...view, input: screen.getByRole('textbox', { name: LABEL }), go: screen.getByRole('button', { name: 'Compare' }) };
}

describe('JobChecksum', () => {
  it('says that the file has the checksum', async () => {
    compare.mockResolvedValue(same);
    const { input, go } = open();
    expect(go).toBeDisabled();
    await userEvent.type(input, '  ');
    expect(go).toBeDisabled();
    await userEvent.click(input);
    await userEvent.paste('BA78  setup.exe\n9f86  other.exe');
    await userEvent.click(go);
    expect(await screen.findByText('The file has this SHA-256 checksum. It arrived unchanged.')).toBeInTheDocument();
    expect(compare.mock.calls).toEqual([['j1', '  BA78  setup.exe\n9f86  other.exe', expect.any(AbortSignal)]]);
  });

  it('shows the checksum of a file that has another one, until the text changes', async () => {
    compare.mockResolvedValue({ ...same, algorithm: 'MD5', matches: false });
    const { input } = open();
    await userEvent.type(input, '9f86{Enter}');
    expect(input).toHaveValue('9f86'); // Enter compares, it does not begin a line
    expect(await screen.findByText('The file has another MD5 checksum:')).toBeInTheDocument();
    expect(screen.getByText('ba78')).toBeInTheDocument();
    expect(screen.getByText('It is damaged, or the checksum belongs to another file or version.')).toBeInTheDocument();
    await userEvent.type(input, '0');
    expect(screen.queryByText('ba78')).not.toBeInTheDocument();
  });

  it('says why nothing could be compared', async () => {
    compare.mockRejectedValueOnce(new Error('This is not a checksum.')).mockRejectedValueOnce('x').mockResolvedValue(same);
    const { input, go } = open();
    await userEvent.type(input, 'abc');
    await userEvent.click(go);
    expect(await screen.findByRole('alert')).toHaveTextContent('This is not a checksum.');
    await userEvent.click(go);
    expect(await screen.findByText('The file could not be compared. Try again.')).toBeInTheDocument();
    await userEvent.click(go);
    expect(await screen.findByText(/It arrived unchanged/)).toBeInTheDocument();
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  });

  it('can be stopped, and stops when the details are closed', async () => {
    compare.mockImplementation((_id, _text, signal) => new Promise((_, reject) => {
      signal.addEventListener('abort', () => reject(new Error('aborted')));
    }));
    const { input, go, unmount } = open();
    await userEvent.type(input, 'ba78{Enter}{Enter}');
    expect(screen.getByRole('status')).toHaveTextContent('Reading the file…');
    expect(compare).toHaveBeenCalledTimes(1);
    expect(go).toBeDisabled();
    await userEvent.type(input, '0');
    expect(input).toHaveValue('ba78');

    await userEvent.click(screen.getByRole('button', { name: 'Stop' }));
    await waitFor(() => expect(screen.getByRole('status')).toBeEmptyDOMElement());
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    expect(go).toBeEnabled();

    await userEvent.click(go);
    const signal = compare.mock.calls[1][2];
    expect(signal.aborted).toBe(false);
    unmount();
    expect(signal.aborted).toBe(true);
  });
});

describe('JobDetails', () => {
  const job = { id: 'j1', type: 'download', status: 'completed', source: 'https://e/a', finalPath: 'C:\\a', createdAt: '2027-01-02T10:00:00Z' } as Job;
  it.each([
    ['a finished download', {}, true],
    ['a paused download', { status: 'paused' as const }, false],
    ['a download whose file is not known', { finalPath: '' }, false],
    ['a video', { type: 'media' as const }, false],
    ['a torrent', { type: 'torrent' as const }, false],
  ])('offers the comparison for %s', (_, overrides, offered) => {
    render(<JobDetails job={{ ...job, ...overrides }} capabilities={null} />);
    expect(screen.queryByRole('textbox', { name: LABEL }) !== null).toBe(offered);
  });
});
