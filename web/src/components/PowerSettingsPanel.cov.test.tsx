import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { AppSettings, TrackerSource } from '../types';
import { PowerSettingsPanel } from './PowerSettingsPanel';
import * as api from '../api';

vi.mock('../api', () => ({
  getSettings: vi.fn(),
  getTrackerSources: vi.fn(),
  createTrackerSource: vi.fn(),
  updateTrackerSource: vi.fn(),
  deleteTrackerSource: vi.fn(),
  refreshAllTrackerSources: vi.fn(),
  refreshTrackerSource: vi.fn(),
}));

const baseSettings: AppSettings = {
  network: {
    globalDownloadLimitBytesPerSecond: 0,
    proxy: { mode: 'disabled', hasPassword: false },
    userAgent: '',
    httpHeaders: [
      { name: 'X-Plain', value: 'one' },
      { name: 'Authorization', sensitive: true, hasValue: true },
      { name: 'X-Empty' },
    ],
    retryPolicy: { maxAttempts: 0, retryWaitSeconds: 0 },
    timeoutPolicy: { connectTimeoutSeconds: 0, requestTimeoutSeconds: 0 },
    directConnections: { split: 5, maxConnectionsPerServer: 1, minSplitSizeBytes: 20 << 20 },
  },
  torrent: {
    downloadLimitBytesPerSecond: 0,
    uploadLimitBytesPerSecond: 0,
    seedingPolicy: { mode: 'none' },
    applyTrackerSubscriptionsToNewTorrents: false,
    manageQBitGlobalNetworkSettings: false,
  },
} as AppSettings;

const source: TrackerSource = {
  id: 's1', name: 'Src', url: 'https://lists/x', enabled: true, refreshIntervalSeconds: 900, trackerCount: 3,
} as TrackerSource;

/** Returns the form control inside the Nth <label> whose own text equals `text`. */
function field(text: string, nth = 0): HTMLInputElement {
  const labels = screen.getAllByText(text, { selector: 'label' });
  return labels[nth].querySelector('input,select,textarea') as HTMLInputElement;
}

beforeEach(() => {
  vi.clearAllMocks();
  vi.mocked(api.getTrackerSources).mockResolvedValue([]);
});

describe('PowerSettingsPanel save payload', () => {
  it('renders sensitive headers as <configured> markers', () => {
    render(<PowerSettingsPanel settings={baseSettings} onSave={vi.fn()} />);
    expect(screen.getByPlaceholderText('Name: value')).toHaveValue('X-Plain: one\nAuthorization: <configured>\nX-Empty: ');
  });

  it('sends every edited network, direct and torrent field', async () => {
    const onSave = vi.fn().mockResolvedValue(undefined);
    const onDirtyChange = vi.fn();
    render(<PowerSettingsPanel settings={baseSettings} onSave={onSave} onDirtyChange={onDirtyChange} />);

    fireEvent.change(field('Global download limit (MiB/s, 0 = no limit)'), { target: { value: '1.5' } });
    fireEvent.change(field('Proxy mode'), { target: { value: 'custom' } });
    fireEvent.change(field('Protocol'), { target: { value: 'socks5' } });
    fireEvent.change(field('Host'), { target: { value: 'proxy.lan' } });
    fireEvent.change(field('Port'), { target: { value: '1080' } });
    fireEvent.change(field('Username'), { target: { value: 'bob' } });
    fireEvent.change(field('User-Agent'), { target: { value: 'UA/1' } });
    fireEvent.change(screen.getByPlaceholderText('Name: value'), {
      target: { value: 'X-Plain: two\nAuthorization: <configured>\nCookie: <clear>\n\n' },
    });
    fireEvent.change(field('Retry attempts'), { target: { value: '4' } });
    fireEvent.change(field('Retry wait (seconds)'), { target: { value: '6' } });
    fireEvent.change(field('Connect timeout (seconds)'), { target: { value: '7' } });
    fireEvent.change(field('Request timeout (seconds)'), { target: { value: '8' } });
    fireEvent.change(field('Splits'), { target: { value: '9' } });
    fireEvent.change(field('Connections/server'), { target: { value: '3' } });
    fireEvent.change(field('Minimum split (MiB)'), { target: { value: '2' } });
    fireEvent.change(field('Download limit (MiB/s, 0 = no limit)'), { target: { value: '100' } });
    fireEvent.change(field('Upload limit (MiB/s, 0 = no limit)'), { target: { value: '0.5' } });
    fireEvent.change(field('Default seeding policy'), { target: { value: 'ratio_or_duration' } });
    fireEvent.change(field('Ratio target'), { target: { value: '1.5' } });
    fireEvent.change(field('Active hours'), { target: { value: '2' } });
    fireEvent.click(field('Apply subscriptions to new public torrents'));
    fireEvent.change(screen.getByLabelText('qBittorrent Web API endpoint URL'), { target: { value: 'http://127.0.0.1:9090' } });
    fireEvent.change(screen.getByLabelText('qBittorrent username'), { target: { value: 'qb' } });

    expect(onDirtyChange).toHaveBeenLastCalledWith(true);
    expect(screen.getByText(/Unsaved changes/)).toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Save network controls' }));
    await waitFor(() => expect(onSave).toHaveBeenCalledTimes(1));
    expect(onSave.mock.calls[0][0]).toEqual({
      network: {
        globalDownloadLimitBytesPerSecond: 1572864,
        proxy: { mode: 'custom', protocol: 'socks5', host: 'proxy.lan', port: 1080, username: 'bob' },
        proxyPassword: undefined,
        clearProxyPassword: false,
        userAgent: 'UA/1',
        httpHeaders: [
          { name: 'X-Plain', value: 'two' },
          { name: 'Authorization', hasValue: true, sensitive: true },
          { name: 'Cookie', clearValue: true },
        ],
        retryPolicy: { maxAttempts: 4, retryWaitSeconds: 6 },
        timeoutPolicy: { connectTimeoutSeconds: 7, requestTimeoutSeconds: 8 },
        directConnections: { split: 9, maxConnectionsPerServer: 3, minSplitSizeBytes: 2 * (1 << 20) },
        directEngine: '',
        torrentEngine: '',
      },
      torrent: {
        downloadLimitBytesPerSecond: 104857600,
        uploadLimitBytesPerSecond: 524288,
        seedingPolicy: { mode: 'ratio_or_duration', ratioLimit: 1.5, timeLimitSeconds: 7200 },
        applyTrackerSubscriptionsToNewTorrents: true,
        manageQBitGlobalNetworkSettings: false,
      },
      qbittorrent: { url: 'http://127.0.0.1:9090', username: 'qb', password: undefined, clearPassword: false },
    });
    expect(await screen.findByRole('status')).toHaveTextContent(/Settings saved/);
    await waitFor(() => expect(onDirtyChange).toHaveBeenLastCalledWith(false));
    expect(screen.queryByText(/Unsaved changes/)).not.toBeInTheDocument();
  });

  it('sends only the proxy mode for non-custom proxies and the duration-only seeding policy', async () => {
    const onSave = vi.fn().mockResolvedValue(undefined);
    render(<PowerSettingsPanel settings={baseSettings} onSave={onSave} />);
    fireEvent.change(field('Proxy mode'), { target: { value: 'system' } });
    fireEvent.change(field('Default seeding policy'), { target: { value: 'duration' } });
    expect(screen.queryAllByText('Ratio target', { selector: 'label' })).toHaveLength(0);
    fireEvent.click(screen.getByRole('button', { name: 'Save network controls' }));
    await waitFor(() => expect(onSave).toHaveBeenCalled());
    const payload = onSave.mock.calls[0][0];
    expect(payload.network.proxy).toEqual({ mode: 'system' });
    expect(payload.torrent.seedingPolicy).toEqual({ mode: 'duration', timeLimitSeconds: 86400 });
  });

  it('shows an alert and keeps edits when the save fails with a non-Error', async () => {
    const onSave = vi.fn().mockRejectedValue('backend down');
    render(<PowerSettingsPanel settings={baseSettings} onSave={onSave} />);
    fireEvent.change(field('Splits'), { target: { value: '7' } });
    fireEvent.click(screen.getByRole('button', { name: 'Save network controls' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('Settings were not saved: backend down');
    expect(field('Splits')).toHaveValue(7);
    expect(screen.getByText(/Unsaved changes/)).toBeInTheDocument();
  });

  it('renders with null settings using defaults', () => {
    render(<PowerSettingsPanel settings={null} onSave={vi.fn()} activeSection="none" />);
    expect(screen.getByLabelText('qBittorrent Web API endpoint URL')).toHaveValue('http://127.0.0.1:8081');
    expect(screen.getByLabelText('qBittorrent username')).toHaveValue('admin');
    expect(field('Minimum split (MiB)')).toHaveValue(20);
    // activeSection 'none' hides every section, including the save bar.
    expect(screen.queryByRole('button', { name: 'Save network controls' })).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Save network controls', hidden: true }).closest('div')).not.toBeVisible();
  });
});

describe('PowerSettingsPanel tracker sources', () => {
  it('treats a failing source list as empty', async () => {
    vi.mocked(api.getTrackerSources).mockRejectedValue(new Error('down'));
    render(<PowerSettingsPanel settings={baseSettings} onSave={vi.fn()} />);
    await waitFor(() => expect(api.getTrackerSources).toHaveBeenCalled());
    expect(screen.queryByLabelText(/Tracker name/)).not.toBeInTheDocument();
  });

  it('shows per-row errors for save, refresh, delete and toggle failures and reverts the toggle', async () => {
    vi.mocked(api.getTrackerSources).mockResolvedValue([source]);
    vi.mocked(api.updateTrackerSource).mockRejectedValue(new Error('update failed'));
    vi.mocked(api.refreshTrackerSource).mockRejectedValue(new Error('refresh failed'));
    vi.mocked(api.deleteTrackerSource).mockRejectedValue(new Error('delete failed'));
    render(<PowerSettingsPanel settings={baseSettings} onSave={vi.fn()} activeSection="trackers" />);

    const nameInput = await screen.findByLabelText('Tracker name Src');
    fireEvent.change(nameInput, { target: { value: 'Renamed' } });
    fireEvent.change(screen.getByLabelText('Tracker URL Src'), { target: { value: 'https://lists/y' } });
    expect(screen.getByText(/Last checked: Never/)).toBeInTheDocument();

    const enabled = screen.getByLabelText('Enabled Src');
    fireEvent.click(enabled);
    expect(await screen.findByRole('alert')).toHaveTextContent('update failed');
    expect(api.updateTrackerSource).toHaveBeenCalledWith('s1', {
      name: 'Renamed', url: 'https://lists/y', enabled: false, refreshIntervalSeconds: 900,
    });
    await waitFor(() => expect(enabled).toBeChecked());

    const row = nameInput.closest('.tracker-source-row') as HTMLElement;
    fireEvent.click(row.querySelector('button')!); // Save
    await waitFor(() => expect(api.updateTrackerSource).toHaveBeenCalledTimes(2));

    fireEvent.click(screen.getByRole('button', { name: 'Refresh' }));
    expect(await screen.findByText('refresh failed')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Delete' }));
    expect(await screen.findByText('delete failed')).toBeInTheDocument();
    // Failed delete keeps the row.
    expect(screen.getByLabelText('Tracker name Src')).toBeInTheDocument();
  });

  it('reports add-source and refresh-all failures', async () => {
    vi.mocked(api.createTrackerSource).mockRejectedValue(new Error('bad url'));
    vi.mocked(api.refreshAllTrackerSources).mockRejectedValue(new Error('refresh all failed'));
    render(<PowerSettingsPanel settings={baseSettings} onSave={vi.fn()} activeSection="trackers" />);
    fireEvent.change(screen.getByLabelText('New tracker source name'), { target: { value: 'N' } });
    fireEvent.click(screen.getByRole('button', { name: 'Add source' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('bad url');
    expect(screen.getByLabelText('New tracker source name')).toHaveValue('N');

    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: 'Refresh all' }));
    });
    expect(await screen.findByText('refresh all failed')).toBeInTheDocument();
  });

  it('selects the direct-download engine and saves the choice', async () => {
    const onSave = vi.fn().mockResolvedValue(undefined);
    render(<PowerSettingsPanel settings={baseSettings} onSave={onSave} />);
    const builtIn = screen.getByRole('radio', { name: 'Built-in engine' });
    const aria2 = screen.getByRole('radio', { name: 'aria2' });
    expect(builtIn).toBeChecked();
    expect(builtIn).toHaveAccessibleDescription(/Faster for large files\. Nothing else has to be installed\./);
    expect(aria2).toHaveAccessibleDescription(/Faster for many small files\. You install aria2 yourself and keep it running\./);
    expect(screen.queryByTestId('aria2-state')).toBeNull(); // nothing is known
    expect(screen.getByTestId('direct-engine-hint')).not.toHaveTextContent('HTTP proxies');
    fireEvent.click(aria2);
    expect(aria2).toBeChecked();
    expect(screen.getByTestId('direct-engine-hint')).toHaveTextContent('aria2 works only with HTTP proxies');
    fireEvent.change(field('Proxy mode'), { target: { value: 'system' } });
    expect(screen.getByTestId('direct-engine-hint')).toHaveTextContent('does not use the proxy that is set in Windows');
    expect(screen.getByText(/Unsaved changes/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Save network controls' }));
    await waitFor(() => expect(onSave).toHaveBeenCalledTimes(1));
    expect(onSave.mock.calls[0][0].network.directEngine).toBe('aria2');
  });

  it('selects the torrent engine, says what automatic means and shows the qBittorrent fields only when they matter', async () => {
    const onSave = vi.fn().mockResolvedValue(undefined);
    render(<PowerSettingsPanel settings={{ ...baseSettings, torrentEngineAutomatic: 'torrent' }} onSave={onSave} />);
    const select = screen.getByLabelText('Torrent engine') as HTMLSelectElement;
    const connection = () => screen.queryByLabelText('qBittorrent Web API endpoint URL');
    expect(select.value).toBe('');
    expect(select.selectedOptions[0]).toHaveTextContent('Automatic (now: built-in)');
    expect(screen.getByTestId('torrent-engine-hint')).toHaveTextContent('nothing has to be installed');
    expect(connection()).toBeNull();
    fireEvent.change(select, { target: { value: 'qbittorrent' } });
    expect(screen.getByTestId('torrent-engine-hint')).toHaveTextContent('New torrents are added to qBittorrent');
    expect(connection()).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Save network controls' }));
    await waitFor(() => expect(onSave).toHaveBeenCalledTimes(1));
    expect(onSave.mock.calls[0][0].network.torrentEngine).toBe('qbittorrent');
  });

  it('keeps the connection for the old torrents of someone who changes to the built-in engine', () => {
    render(<PowerSettingsPanel settings={{ ...baseSettings, torrentEngineAutomatic: 'qbittorrent' }} onSave={vi.fn()} />);
    const select = screen.getByLabelText('Torrent engine') as HTMLSelectElement;
    expect(select.selectedOptions[0]).toHaveTextContent('Automatic (now: qBittorrent)');
    expect(screen.getByTestId('torrent-engine-hint')).toHaveTextContent('because you already use it with GoDownloader');
    fireEvent.change(select, { target: { value: 'torrent' } });
    expect(screen.getByTestId('torrent-engine-hint')).toHaveTextContent('not a proxy or VPN that is set in qBittorrent');
    expect(screen.getByLabelText('qBittorrent username')).toBeInTheDocument();
    expect(screen.getByText('Only torrents that were added with qBittorrent use this connection.')).toBeInTheDocument();
  });

  it('shows a saved built-in engine choice', () => {
    const settings = { ...baseSettings, network: { ...baseSettings.network!, directEngine: 'native_http' as const } };
    render(<PowerSettingsPanel settings={settings} onSave={vi.fn()} />);
    expect(screen.getByRole('radio', { name: 'Built-in engine' })).toBeChecked();
  });

  it('shows what counts when nothing is chosen, and keeps that', async () => {
    const onSave = vi.fn().mockResolvedValue(undefined);
    render(<PowerSettingsPanel settings={{ ...baseSettings, directEngineAutomatic: 'aria2' }} onSave={onSave} />);
    expect(screen.getByRole('radio', { name: 'aria2' })).toBeChecked();
    fireEvent.click(screen.getByRole('button', { name: 'Save network controls' }));
    await waitFor(() => expect(onSave).toHaveBeenCalledTimes(1));
    expect(onSave.mock.calls[0][0].network.directEngine).toBe('');
  });

  it('says what is known about aria2, read again when the section is opened and after saving', async () => {
    const known = (ready: boolean) => ({ ...baseSettings, aria2: { ready, checkedAt: '2026-07-30T10:00:00Z' } });
    vi.mocked(api.getSettings).mockResolvedValue(known(true));
    const panel = (section: 'network' | 'direct', settings: AppSettings) => (
      <PowerSettingsPanel settings={settings} onSave={vi.fn()} activeSection={section} />
    );
    const first = known(false);
    const { rerender } = render(panel('network', first));
    expect(api.getSettings).not.toHaveBeenCalled();
    expect(screen.getByTestId('aria2-state')).toHaveTextContent(/^Not ready when last checked \(/);
    rerender(panel('direct', first));
    await waitFor(() => expect(screen.getByTestId('aria2-state')).toHaveTextContent(/^Ready when last checked \(/));
    vi.mocked(api.getSettings).mockRejectedValue(new Error('No answer.'));
    rerender(panel('direct', known(false))); // as after saving
    await waitFor(() => expect(api.getSettings).toHaveBeenCalledTimes(2));
    expect(screen.getByTestId('aria2-state')).toHaveTextContent(/^Ready/);
  });
});
