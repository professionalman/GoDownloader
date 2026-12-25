import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import * as api from '../../api';
import type { SharedFolder } from '../../types';
import { DownloadForm, type DownloadFormProps } from './DownloadForm';
import { isDriveFolder } from './driveFolder';

vi.mock('../../api', async () => {
  const actual = await vi.importActual<typeof import('../../api')>('../../api');
  return { ...actual, getCategories: vi.fn(), resolveCapabilities: vi.fn(), listSharedFolder: vi.fn() };
});

const LINK = 'https://drive.google.com/drive/folders/1RWyS2BpmLiaiWmlkkk-IvY1wHb-O2AcO?usp=sharing';
const file = (name: string, folder: string) => ({ name, folder, source: `https://drive.google.com/file/d/${name}/view` });
const course: SharedFolder = {
  name: 'Course',
  files: [file('intro.mp4', 'Course'), file('a.mp4', 'Course/Week 1'), file('b.mp4', 'Course/Week 1')],
  documents: 0,
  unread: 0,
  truncated: false,
};

const box = () => screen.getByLabelText('Download source');
const button = (name: string | RegExp) => screen.getByRole('button', { name });

async function open(result: Partial<SharedFolder> | Error, onSubmit = vi.fn<DownloadFormProps['onSubmit']>().mockResolvedValue({ failures: [] })) {
  if (result instanceof Error) vi.mocked(api.listSharedFolder).mockRejectedValue(result);
  else vi.mocked(api.listSharedFolder).mockResolvedValue({ ...course, ...result });
  render(<DownloadForm onSubmit={onSubmit} />);
  fireEvent.change(box(), { target: { value: LINK } });
  fireEvent.click(button('Start'));
  await waitFor(() => expect(screen.queryByText('Reading the folder…')).not.toBeInTheDocument());
  return onSubmit;
}

beforeEach(() => {
  vi.clearAllMocks();
  vi.mocked(api.getCategories).mockResolvedValue([]);
  vi.mocked(api.resolveCapabilities).mockRejectedValue(new Error('none'));
});

describe('a folder on Google Drive', () => {
  it('starts only the chosen files, with their names and folders', async () => {
    const onSubmit = await open({});
    expect(api.listSharedFolder).toHaveBeenCalledWith(LINK);
    expect(onSubmit).not.toHaveBeenCalled();
    fireEvent.click(screen.getByLabelText('intro.mp4'));
    fireEvent.click(button('Download 2 files'));
    await waitFor(() => expect(box()).toHaveValue(''));
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    const call = onSubmit.mock.calls[0];
    expect(call[0]).toEqual([course.files[1].source, course.files[2].source]);
    expect(call[8]).toEqual([course.files[1], course.files[2]]);
  });

  it('chooses all, none or the files of one folder', async () => {
    await open({});
    fireEvent.click(button('Select none'));
    expect(button('Download 0 files')).toBeDisabled();
    fireEvent.click(screen.getByLabelText('Select every file in Course/Week 1'));
    expect(button('Download 2 files')).toBeEnabled();
    fireEvent.click(screen.getByLabelText('a.mp4'));
    expect((screen.getByLabelText('Select every file in Course/Week 1') as HTMLInputElement).indeterminate).toBe(true);
    fireEvent.click(button('Select all'));
    expect(button('Download 3 files')).toBeEnabled();
  });

  it('says what is missing in the list', async () => {
    await open({ documents: 2, unread: 1, truncated: true });
    expect(screen.getByText(/2 Google documents are left out/)).toBeInTheDocument();
    expect(screen.getByText(/1 folder in it could not be read/)).toBeInTheDocument();
    expect(screen.getByText(/not all of its files are listed/)).toBeInTheDocument();
  });

  it('explains a folder that cannot be read or is empty and keeps the link', async () => {
    await open(new Error('Google Drive did not show what is in this folder.'));
    expect(screen.getByRole('alert')).toHaveTextContent('did not show what is in this folder');
    fireEvent.click(button('Close'));
    expect(box()).toHaveValue(LINK);
    vi.mocked(api.listSharedFolder).mockResolvedValue({ ...course, files: [] });
    fireEvent.click(button('Start'));
    expect(await screen.findByText('There are no files to download in this folder.')).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /^Download/ })).not.toBeInTheDocument();
  });

  it('keeps the links of files that were refused', async () => {
    const onSubmit = vi.fn<DownloadFormProps['onSubmit']>().mockResolvedValue({
      failures: [{ index: 1, source: course.files[1].source, message: 'No space.' }],
    });
    await open({}, onSubmit);
    fireEvent.click(button('Download 3 files'));
    expect(await screen.findByRole('alert')).toHaveTextContent('2 added, 1 not added');
    expect(box()).toHaveValue(course.files[1].source);
  });

  describe('clicked in a browser', () => {
    async function clicked(onSubmit: DownloadFormProps['onSubmit'], text = '') {
      vi.mocked(api.listSharedFolder).mockResolvedValue(course);
      const done = vi.fn();
      const { rerender } = render(<DownloadForm onSubmit={onSubmit} />);
      if (text) fireEvent.change(box(), { target: { value: text } });
      rerender(<DownloadForm onSubmit={onSubmit} browserFolder={LINK} onBrowserFolderDone={done} />);
      await screen.findByLabelText('intro.mp4');
      done.mockImplementation(() => rerender(<DownloadForm onSubmit={onSubmit} onBrowserFolderDone={done} />));
      return done;
    }

    it('starts the chosen files and leaves the box as it is', async () => {
      const onSubmit = vi.fn<DownloadFormProps['onSubmit']>().mockResolvedValue({ failures: [] });
      const done = await clicked(onSubmit, 'https://example.com/other');
      fireEvent.click(button('Download 3 files'));
      await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(1));
      expect(onSubmit.mock.calls[0][8]).toEqual(course.files);
      expect(done).toHaveBeenCalledTimes(1);
      expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
      expect(box()).toHaveValue('https://example.com/other');
    });

    it('adds a refused file to the links in the box', async () => {
      const failure = { index: 0, source: course.files[0].source, message: 'No space.' };
      await clicked(vi.fn<DownloadFormProps['onSubmit']>().mockResolvedValue({ failures: [failure] }), 'https://example.com/other');
      fireEvent.click(button('Select none'));
      fireEvent.click(screen.getByLabelText('intro.mp4'));
      fireEvent.click(button('Download 1 file'));
      expect(await screen.findByRole('alert')).toHaveTextContent('0 added, 1 not added');
      expect(box()).toHaveValue(`https://example.com/other\n${course.files[0].source}`);
    });
  });

  it('knows the links of folders', () => {
    const id = '1RWyS2BpmLiaiWmlkkk-IvY1wHb-O2AcO';
    for (const link of [LINK, `https://drive.google.com/drive/u/1/folders/${id}`, `https://drive.google.com/folderview?usp=x&id=${id}`]) {
      expect(isDriveFolder(link), link).toBe(true);
    }
    for (const link of [`https://drive.google.com/file/d/${id}/view`, `https://example.com/drive/folders/${id}`, 'https://drive.google.com/drive/my-drive', '']) {
      expect(isDriveFolder(link), link).toBe(false);
    }
  });
});
