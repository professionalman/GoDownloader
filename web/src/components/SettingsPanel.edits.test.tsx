import { useState } from 'react';
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { AppSettings, UpdateSettingsPayload } from '../types';
import * as api from '../api';
import { SettingsPanel } from './SettingsPanel';

vi.mock('../api', async (original) => ({
  ...(await original<typeof api>()),
  createCategory: vi.fn(),
  getCategories: vi.fn(),
  getTrackerSources: vi.fn(),
  getMediaAuth: vi.fn(),
  updateMediaAuth: vi.fn(),
  getDesktopPreferences: vi.fn(),
  hasDesktopFiles: vi.fn(),
  pickFolder: vi.fn(),
}));
const m = vi.mocked(api);

const settings = {
  queue: { maxConcurrentDownloads: 3 },
  storage: {
    defaultDownloadDirectory: 'C:\\Downloads',
    temporaryDirectory: 'C:\\Temp',
    minimumFreeSpaceBytes: 1024 ** 3,
    defaultConflictPolicy: 'rename',
  },
  network: {
    globalDownloadLimitBytesPerSecond: 1234567,
    proxy: { mode: 'disabled' },
    userAgent: '', httpHeaders: [], retryPolicy: { maxAttempts: 0, retryWaitSeconds: 0 },
    timeoutPolicy: { connectTimeoutSeconds: 0, requestTimeoutSeconds: 0 },
    directConnections: { split: 5, maxConnectionsPerServer: 1, minSplitSizeBytes: 20 << 20 },
  },
  torrent: {
    downloadLimitBytesPerSecond: 0, uploadLimitBytesPerSecond: 0,
    seedingPolicy: { mode: 'none' }, applyTrackerSubscriptionsToNewTorrents: false,
    manageQBitGlobalNetworkSettings: false,
  },
  qbittorrent: { url: 'http://127.0.0.1:8081', username: 'admin', hasPassword: false },
} as unknown as AppSettings;

/** Like the page: what was saved comes back as completely new settings. */
function Page(props: Partial<Parameters<typeof SettingsPanel>[0]>) {
  const [current, setCurrent] = useState(settings);
  return (
    <SettingsPanel
      {...props}
      settings={current}
      onSave={async (payload) => setCurrent(await save(payload, current))}
      onClose={onClose}
    />
  );
}

const save = vi.fn(async (payload: UpdateSettingsPayload, current: AppSettings) => {
  const copy = structuredClone(current);
  return {
    ...copy,
    ...structuredClone(payload),
    storage: { ...copy.storage, ...payload.storage },
    network: { ...copy.network, ...payload.network },
  } as unknown as AppSettings;
});
const onClose = vi.fn();

function open(props: Partial<Parameters<typeof SettingsPanel>[0]> = {}) {
  render(<Page {...props} />);
}
const goTo = (label: string) => fireEvent.click(screen.getByRole('button', { name: label }));
const type = (label: string | RegExp, value: string) => fireEvent.change(screen.getByLabelText(label), { target: { value } });
const press = (name: string) => act(async () => void fireEvent.click(screen.getByRole('button', { name })));

beforeEach(() => {
  vi.clearAllMocks();
  m.getCategories.mockResolvedValue([]);
  m.getTrackerSources.mockResolvedValue([]);
  m.getDesktopPreferences.mockResolvedValue(null);
  m.getMediaAuth.mockResolvedValue({ mode: 'none', hasCookieFile: false } as never);
  m.hasDesktopFiles.mockReturnValue(false);
});

describe('Settings: saving one group keeps edits in the others', () => {
  it('saves Network while General, Storage and media sign-in still have edits', async () => {
    open();
    type('Max Concurrent Downloads', '7');
    goTo('Storage');
    type('Default download directory', 'D:\\Films');
    goTo('Media Auth');
    fireEvent.click(await screen.findByRole('radio', { name: /Browser session/ }));
    goTo('Network');
    type(/^Global download limit/, '2');
    await press('Save network controls');

    expect(save).toHaveBeenCalledTimes(1);
    expect(save.mock.calls[0][0]).not.toHaveProperty('storage');
    goTo('General');
    expect(screen.getByLabelText('Max Concurrent Downloads')).toHaveValue(7);
    goTo('Storage');
    expect(screen.getByLabelText('Default download directory')).toHaveValue('D:\\Films');
    expect(screen.getByRole('button', { name: 'Save changes' })).toBeInTheDocument();
    goTo('Media Auth');
    expect(screen.getByRole('radio', { name: /Browser session/ })).toBeChecked();
  });

  it('saves General while Network and qBittorrent still have edits', async () => {
    open();
    goTo('Torrents');
    type('qBittorrent Web API endpoint URL', 'http://127.0.0.1:9999');
    goTo('Network');
    type(/^Global download limit/, '2');
    goTo('General');
    type('Max Concurrent Downloads', '7');
    await press('Save changes');
    expect(await screen.findByText('Settings updated successfully.')).toBeInTheDocument();
    goTo('Torrents');
    expect(screen.getByLabelText('qBittorrent Web API endpoint URL')).toHaveValue('http://127.0.0.1:9999');
    goTo('Network');
    expect(screen.getByLabelText(/^Global download limit/)).toHaveValue(2);
    expect(screen.getByText(/They are not applied until you save/)).toBeInTheDocument();
  });

  it('shows what was really stored when it differs from what was typed', async () => {
    save.mockImplementationOnce(async (payload, current) => ({
      ...current,
      storage: { ...current.storage, ...payload.storage, defaultDownloadDirectory: 'D:\\Films' },
    }) as unknown as AppSettings);
    open({ initialSection: 'storage' });
    type('Default download directory', 'D:\\Films\\');
    await press('Save changes');
    expect(screen.getByLabelText('Default download directory')).toHaveValue('D:\\Films');
    expect(screen.queryByRole('button', { name: 'Save changes' })).toBeNull();
  });

  it('keeps the edits after a failed save', async () => {
    save.mockRejectedValueOnce(new Error('The folder does not exist.'));
    open({ initialSection: 'storage' });
    type('Default download directory', 'X:\\Nothing');
    await press('Save changes');
    expect(screen.getByRole('alert')).toHaveTextContent('The folder does not exist.');
    expect(screen.getByLabelText('Default download directory')).toHaveValue('X:\\Nothing');
    expect(screen.getByRole('button', { name: 'Save changes' })).toBeInTheDocument();
  });

  it('does not round a stored limit that nobody changed', async () => {
    open({ initialSection: 'network' });
    expect(screen.getByLabelText(/^Global download limit/)).toHaveValue(1.177);
    type('Retry attempts', '4');
    await press('Save network controls');
    expect(save.mock.calls[0][0].network?.globalDownloadLimitBytesPerSecond).toBe(1234567);
  });
});

describe('Settings: closing', () => {
  it('closes at once without edits', async () => {
    open();
    fireEvent.keyDown(window, { key: 'Escape' });
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  const edits: [string, () => unknown][] = [
    ['General', () => type('Max Concurrent Downloads', '7')],
    ['Categories', () => type('Category name', 'Films')],
    ['Media Auth', async () => fireEvent.click(await screen.findByRole('radio', { name: /Browser session/ }))],
    ['Network', () => type('Retry attempts', '4')],
    ['Tracker Sources', () => type('New tracker source name', 'List')],
  ];
  it.each(edits)('asks when something was edited in %s, also from another section', async (section, edit) => {
    open();
    goTo(section);
    await edit();
    goTo('About');
    fireEvent.click(screen.getByRole('button', { name: 'Close settings' }));
    expect(screen.getByRole('alertdialog', { name: 'You have unsaved changes.' })).toBeInTheDocument();

    // One Escape closes only the question.
    fireEvent.keyDown(window, { key: 'Escape' });
    expect(screen.queryByRole('alertdialog')).toBeNull();
    expect(onClose).not.toHaveBeenCalled();

    fireEvent.keyDown(window, { key: 'Escape' });
    fireEvent.click(screen.getByRole('button', { name: 'Keep editing' }));
    expect(onClose).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole('button', { name: 'Close' }));
    fireEvent.click(screen.getByRole('button', { name: 'Discard and close' }));
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it('does not ask after the edits were saved', async () => {
    m.updateMediaAuth.mockResolvedValue({ mode: 'browser', browser: 'edge', hasCookieFile: false } as never);
    open({ initialSection: 'media-auth' });
    fireEvent.click(await screen.findByRole('radio', { name: /Browser session/ }));
    await press('Save Media Auth');
    fireEvent.keyDown(window, { key: 'Escape' });
    expect(onClose).toHaveBeenCalledTimes(1);
  });
});

describe('Settings: folders and sections', () => {
  it('opens on the section that was asked for', async () => {
    open({ initialSection: 'about' });
    expect(screen.getByRole('button', { name: 'About' })).toHaveAttribute('aria-current', 'true');
    expect(await screen.findByTestId('about-panel')).toHaveTextContent('Deno');
  });

  it('offers no "Browse..." in the browser', () => {
    open({ initialSection: 'storage' });
    expect(screen.queryByText('Browse...')).toBeNull();
  });

  it('takes over the chosen folder for downloads and categories', async () => {
    m.hasDesktopFiles.mockReturnValue(true);
    open({ initialSection: 'storage' });
    m.pickFolder.mockResolvedValueOnce(null);
    await press('Browse... Default download directory');
    expect(m.pickFolder).toHaveBeenCalledWith('C:\\Downloads');
    expect(screen.getByLabelText('Default download directory')).toHaveValue('C:\\Downloads');
    m.pickFolder.mockResolvedValueOnce('D:\\Films');
    await press('Browse... Default download directory');
    expect(screen.getByLabelText('Default download directory')).toHaveValue('D:\\Films');
    m.pickFolder.mockRejectedValueOnce(new Error('The folder dialog could not be opened.'));
    await press('Browse... Temporary working directory');
    expect(screen.getByRole('alert')).toHaveTextContent('The folder dialog could not be opened.');

    goTo('Categories');
    m.pickFolder.mockResolvedValueOnce('D:\\Music');
    await press('Browse... Category directory');
    expect(screen.getByLabelText('Category directory')).toHaveValue('D:\\Music');
  });

  it('warns about a download folder that Windows hides', () => {
    open({ initialSection: 'storage' });
    const hint = 'This folder is hidden by Windows. Choose another folder to find your files easily. Files already downloaded stay where they are.';
    expect(screen.queryByText(hint)).toBeNull();
    type('Default download directory', 'C:\\Users\\Me\\AppData\\Roaming\\GoDownloader\\downloads');
    expect(screen.getByText(hint)).toBeInTheDocument();
    type('Default download directory', 'C:\\Users\\Me\\AppData\\Roaming\\GoDownloaderFiles');
    expect(screen.queryByText(hint)).toBeNull();
  });

  it('does not replace a category that is being typed with another one', async () => {
    m.getCategories.mockResolvedValue([
      { id: 'c1', name: 'Films', directory: 'D:\\Films' },
      { id: 'c2', name: 'Music', directory: 'D:\\Music' },
    ] as never);
    open({ initialSection: 'categories' });
    fireEvent.click(await screen.findByRole('button', { name: 'Edit Films' }));
    type('Category name', 'Movies');
    expect(screen.getByRole('button', { name: 'Edit Music' })).toBeDisabled();

    await press('Cancel');
    expect(screen.getByLabelText('Category name')).toHaveValue('');
    expect(screen.getByRole('button', { name: 'Add' })).toBeInTheDocument();
    await press('Edit Music');
    expect(screen.getByLabelText('Category name')).toHaveValue('Music');
  });

  it('tells the page when a category was added', async () => {
    const onCategoriesChanged = vi.fn();
    m.createCategory.mockResolvedValue({} as never);
    open({ initialSection: 'categories', onCategoriesChanged });
    type('Category name', 'Films');
    type('Category directory', 'D:\\Films');
    await press('Add');
    await waitFor(() => expect(onCategoriesChanged).toHaveBeenCalledTimes(1));
  });
});
