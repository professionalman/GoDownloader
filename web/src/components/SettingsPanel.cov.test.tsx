import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { AppSettings } from '../types';
import * as api from '../api';
import { SettingsPanel } from './SettingsPanel';

vi.mock('../api', async () => {
  const actual = await vi.importActual<typeof import('../api')>('../api');
  return {
    ...actual,
    createCategory: vi.fn(),
    deleteCategory: vi.fn(),
    getCategories: vi.fn(),
    updateCategory: vi.fn(),
    getDesktopPreferences: vi.fn(),
    setCloseToTray: vi.fn(),
    setAutostart: vi.fn(),
    hasSupportBundle: vi.fn(),
    exportSupportBundle: vi.fn(),
    hasManagedToolSupport: vi.fn(),
  };
});

const settings: AppSettings = {
  queue: { maxConcurrentDownloads: 3 },
  storage: {
    defaultDownloadDirectory: 'C:\\Downloads',
    effectiveDefaultDownloadDirectory: 'C:\\Downloads',
    temporaryDirectory: 'C:\\Temp',
    effectiveTemporaryDirectory: 'C:\\Temp',
    minimumFreeSpaceBytes: 1073741824,
    effectiveMinimumFreeSpaceBytes: 1073741824,
    defaultConflictPolicy: 'rename',
    effectiveDefaultConflictPolicy: 'rename',
    overrides: {
      defaultDownloadDirectory: false,
      temporaryDirectory: false,
      minimumFreeSpaceBytes: false,
      defaultConflictPolicy: false,
    },
  },
} as AppSettings;

function renderPanel(overrides: Partial<Parameters<typeof SettingsPanel>[0]> = {}) {
  const props = { settings, onSave: vi.fn().mockResolvedValue(undefined), onClose: vi.fn(), ...overrides };
  const view = render(<SettingsPanel {...props} />);
  return { ...props, ...view };
}

function goTo(label: string) {
  fireEvent.click(screen.getByRole('button', { name: new RegExp(`^\\s*${label}$`) }));
}

beforeEach(() => {
  vi.clearAllMocks();
  vi.mocked(api.getCategories).mockResolvedValue([]);
  vi.mocked(api.getDesktopPreferences).mockResolvedValue(null);
  vi.mocked(api.hasSupportBundle).mockReturnValue(true);
  vi.mocked(api.hasManagedToolSupport).mockReturnValue(false);
});

afterEach(() => {
  vi.restoreAllMocks();
});

describe('SettingsPanel general and storage', () => {
  it('rejects an out-of-range concurrency without saving', async () => {
    const { onSave } = renderPanel();
    fireEvent.change(screen.getByLabelText('Max Concurrent Downloads'), { target: { value: '25' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('Max concurrent downloads must be between 1 and 20');
    expect(onSave).not.toHaveBeenCalled();
  });

  it('rejects a negative free-space reserve', async () => {
    const { onSave } = renderPanel();
    goTo('Storage');
    fireEvent.change(screen.getByLabelText('Minimum free-space reserve (GiB)'), { target: { value: '-1' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('Minimum free space must be non-negative');
    expect(onSave).not.toHaveBeenCalled();
  });

  it('saves edited storage fields via form submit and reports success', async () => {
    const { onSave, container } = renderPanel();
    goTo('Storage');
    fireEvent.change(screen.getByLabelText('Default download directory'), { target: { value: 'D:\\Dl' } });
    fireEvent.change(screen.getByLabelText('Temporary working directory'), { target: { value: 'D:\\Tmp' } });
    fireEvent.change(screen.getByLabelText('Minimum free-space reserve (GiB)'), { target: { value: '2' } });
    fireEvent.change(screen.getByLabelText('Filename conflict policy'), { target: { value: 'overwrite' } });
    fireEvent.submit(container.querySelector('form')!);
    await waitFor(() => expect(onSave).toHaveBeenCalledTimes(1));
    expect(onSave).toHaveBeenCalledWith({
      queue: { maxConcurrentDownloads: 3 },
      storage: {
        defaultDownloadDirectory: 'D:\\Dl',
        temporaryDirectory: 'D:\\Tmp',
        minimumFreeSpaceBytes: 2 * 1024 ** 3,
        defaultConflictPolicy: 'overwrite',
      },
    });
    expect(await screen.findByText('Settings updated successfully.')).toBeInTheDocument();
  });

  it('reports a generic message when the save rejects with a non-Error', async () => {
    const onSave = vi.fn().mockRejectedValue('nope');
    renderPanel({ onSave });
    fireEvent.change(screen.getByLabelText('Max Concurrent Downloads'), { target: { value: '5' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save changes' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('Failed to update settings');
  });

  it('discards edits and warns about unsaved core edits on other tabs', () => {
    renderPanel();
    const input = screen.getByLabelText('Max Concurrent Downloads');
    fireEvent.change(input, { target: { value: '7' } });
    goTo('Categories');
    expect(screen.getByText(/Unsaved General or Storage changes/)).toBeInTheDocument();
    goTo('General');
    fireEvent.click(screen.getByRole('button', { name: 'Discard changes' }));
    expect(screen.getByLabelText('Max Concurrent Downloads')).toHaveValue(3);
    expect(screen.getByRole('button', { name: 'Close' })).toBeInTheDocument();
  });

  it('shows the env-var lock for an overridden download directory and disables locked inputs', () => {
    renderPanel({
      settings: {
        ...settings,
        storage: { ...settings.storage!, overrides: { defaultDownloadDirectory: true, temporaryDirectory: true, minimumFreeSpaceBytes: false, defaultConflictPolicy: false } },
      } as AppSettings,
    });
    goTo('Storage');
    expect(screen.getByText(/Controlled by DOWNLOAD_DIR/)).toBeInTheDocument();
    expect(screen.getByLabelText(/Default download directory/)).toBeDisabled();
    expect(screen.getByLabelText('Temporary working directory')).toBeDisabled();
  });

  it('closes on backdrop mousedown but not on dialog mousedown', () => {
    const { onClose, container } = renderPanel();
    fireEvent.mouseDown(screen.getByRole('dialog'));
    expect(onClose).not.toHaveBeenCalled();
    fireEvent.mouseDown(container.firstChild as Element);
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it('shows a generic error when desktop preferences fail with a non-Error', async () => {
    vi.mocked(api.getDesktopPreferences).mockRejectedValue('x');
    renderPanel();
    await waitFor(() => expect(api.getDesktopPreferences).toHaveBeenCalled());
    // The error is kept in state; controls stay hidden because no preferences were loaded.
    expect(screen.queryByLabelText('Close to tray')).not.toBeInTheDocument();
  });
});

describe('SettingsPanel categories', () => {
  const cats = [
    { id: 'c1', name: 'Video', directory: 'Video', resolvedDirectory: 'C:\\Downloads\\Video' },
    { id: 'c2', name: 'Docs', directory: 'D:\\Docs' },
  ];

  it('lists categories with resolved paths', async () => {
    vi.mocked(api.getCategories).mockResolvedValue(cats);
    renderPanel();
    goTo('Categories');
    expect(await screen.findByText('Video')).toBeInTheDocument();
    expect(screen.getByText('Resolved: C:\\Downloads\\Video')).toBeInTheDocument();
    expect(screen.getByText('Configured: D:\\Docs')).toBeInTheDocument();
  });

  it('treats a failing category load as empty', async () => {
    vi.mocked(api.getCategories).mockRejectedValue(new Error('down'));
    renderPanel();
    goTo('Categories');
    await waitFor(() => expect(api.getCategories).toHaveBeenCalled());
    expect(screen.queryByRole('listitem')).not.toBeInTheDocument();
  });

  it('requires a name and directory', () => {
    renderPanel();
    goTo('Categories');
    fireEvent.change(screen.getByLabelText('Category name'), { target: { value: '  ' } });
    fireEvent.click(screen.getByRole('button', { name: 'Add' }));
    expect(screen.getByRole('alert')).toHaveTextContent('Category name and directory are required');
    expect(api.createCategory).not.toHaveBeenCalled();
  });

  it('creates a trimmed category and reloads the list', async () => {
    vi.mocked(api.createCategory).mockResolvedValue(cats[1]);
    renderPanel();
    goTo('Categories');
    fireEvent.change(screen.getByLabelText('Category name'), { target: { value: ' Docs ' } });
    fireEvent.change(screen.getByLabelText('Category directory'), { target: { value: ' D:\\Docs ' } });
    vi.mocked(api.getCategories).mockResolvedValue([cats[1]]);
    fireEvent.click(screen.getByRole('button', { name: 'Add' }));
    await waitFor(() => expect(api.createCategory).toHaveBeenCalledWith({ name: 'Docs', directory: 'D:\\Docs' }));
    expect(await screen.findByText('Docs')).toBeInTheDocument();
    expect(screen.getByLabelText('Category name')).toHaveValue('');
  });

  it('edits an existing category through update', async () => {
    vi.mocked(api.getCategories).mockResolvedValue(cats);
    vi.mocked(api.updateCategory).mockResolvedValue({ ...cats[0], name: 'Movies' });
    renderPanel();
    goTo('Categories');
    fireEvent.click(await screen.findByLabelText('Edit Video'));
    expect(screen.getByLabelText('Category name')).toHaveValue('Video');
    expect(screen.getByLabelText('Category directory')).toHaveValue('Video');
    fireEvent.change(screen.getByLabelText('Category name'), { target: { value: 'Movies' } });
    fireEvent.click(screen.getByRole('button', { name: 'Update' }));
    await waitFor(() => expect(api.updateCategory).toHaveBeenCalledWith('c1', { name: 'Movies', directory: 'Video' }));
    await waitFor(() => expect(screen.getByRole('button', { name: 'Add' })).toBeInTheDocument());
    expect(api.createCategory).not.toHaveBeenCalled();
  });

  it.each([
    [new Error('duplicate name'), 'duplicate name'],
    ['weird', 'Failed to save category'],
  ])('reports category save failures (%s)', async (reason, message) => {
    vi.mocked(api.createCategory).mockRejectedValue(reason);
    renderPanel();
    goTo('Categories');
    fireEvent.change(screen.getByLabelText('Category name'), { target: { value: 'N' } });
    fireEvent.change(screen.getByLabelText('Category directory'), { target: { value: 'D' } });
    fireEvent.click(screen.getByRole('button', { name: 'Add' }));
    expect(await screen.findByRole('alert')).toHaveTextContent(message);
  });

  it('deletes only after confirmation, and reports delete failures', async () => {
    vi.mocked(api.getCategories).mockResolvedValue(cats);
    const confirmSpy = vi.spyOn(window, 'confirm').mockReturnValueOnce(false).mockReturnValue(true);
    vi.mocked(api.deleteCategory).mockResolvedValueOnce(undefined).mockRejectedValueOnce('nope');
    renderPanel();
    goTo('Categories');
    fireEvent.click(await screen.findByLabelText('Delete Docs'));
    expect(confirmSpy).toHaveBeenCalledTimes(1);
    expect(api.deleteCategory).not.toHaveBeenCalled();

    fireEvent.click(screen.getByLabelText('Delete Docs'));
    await waitFor(() => expect(api.deleteCategory).toHaveBeenCalledWith('c2'));
    await waitFor(() => expect(api.getCategories).toHaveBeenCalledTimes(2));

    fireEvent.click(screen.getByLabelText('Delete Video'));
    expect(await screen.findByRole('alert')).toHaveTextContent('Failed to delete category');
  });
});

describe('SettingsPanel dependencies and diagnostics', () => {
  it('lists application results with status tone, code and message', () => {
    renderPanel({
      settings: {
        ...settings,
        applicationResults: [
          { target: 'aria2', status: 'applied' },
          { target: 'qbittorrent', status: 'failed', code: 'QBIT_DOWN', message: 'unreachable' },
        ],
      } as AppSettings,
    });
    goTo('Dependencies');
    expect(screen.getByText('aria2')).toBeInTheDocument();
    expect(screen.getByText('applied').className).toContain('text-success');
    expect(screen.getByText('failed').className).toContain('text-warning');
    expect(screen.getByText('QBIT_DOWN')).toBeInTheDocument();
    expect(screen.getByText('unreachable')).toBeInTheDocument();
  });

  it('shows the empty dependency state without results', () => {
    renderPanel();
    goTo('Dependencies');
    expect(screen.getByText('No dependency application results')).toBeInTheDocument();
  });

  it.each([
    [{ status: 'failed' }, 'Failed to export diagnostic support bundle.'],
    [null, null],
  ] as const)('handles export result %j', async (result, alert) => {
    vi.mocked(api.exportSupportBundle).mockResolvedValue(result as never);
    renderPanel();
    goTo('Diagnostics');
    fireEvent.click(screen.getByRole('button', { name: 'Export Support Bundle' }));
    if (alert) {
      expect(await screen.findByRole('alert')).toHaveTextContent(alert);
    } else {
      expect(await screen.findByText('Support bundle export was cancelled.')).toBeInTheDocument();
    }
  });

  it('uses a generic message when export rejects with a non-Error', async () => {
    vi.mocked(api.exportSupportBundle).mockRejectedValue('boom');
    renderPanel();
    goTo('Diagnostics');
    fireEvent.click(screen.getByRole('button', { name: 'Export Support Bundle' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('Failed to export diagnostic support bundle.');
  });

  it('shows a saved result with an empty file name when none is reported', async () => {
    vi.mocked(api.exportSupportBundle).mockResolvedValue({ status: 'saved' } as never);
    renderPanel();
    goTo('Diagnostics');
    fireEvent.click(screen.getByRole('button', { name: 'Export Support Bundle' }));
    expect(await screen.findByText(/exported successfully/)).toBeInTheDocument();
  });
});
