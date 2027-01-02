import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { AppSettings } from '../types';
import { PowerSettingsPanel } from './PowerSettingsPanel';
import { SettingsPanel } from './SettingsPanel';
import * as api from '../api';

// D-5 (V0.9.1 Stage B): the only "Save network controls" button lived inside the Torrents section, so the Network and
// Direct Downloads tabs could not save, and leaving the network tabs silently discarded unsaved edits.

vi.mock('../api', () => ({
  getSettings: () => Promise.reject(new Error('not needed here')),
  getTrackerSources: vi.fn(),
  createTrackerSource: vi.fn(),
  updateTrackerSource: vi.fn(),
  deleteTrackerSource: vi.fn(),
  refreshAllTrackerSources: vi.fn(),
  refreshTrackerSource: vi.fn(),
  createCategory: vi.fn(),
  deleteCategory: vi.fn(),
  getCategories: vi.fn(),
  updateCategory: vi.fn(),
  getDesktopPreferences: vi.fn(),
  setCloseToTray: vi.fn(),
  setAutostart: vi.fn(),
  hasSupportBundle: vi.fn(),
  hasBrowserConnections: () => false,
  exportSupportBundle: vi.fn(),
  hasManagedToolSupport: vi.fn(),
  hasDesktopFiles: vi.fn(),
  pickFolder: vi.fn(),
}));

const settings: AppSettings = {
  queue: { maxConcurrentDownloads: 3 },
  network: {
    globalDownloadLimitBytesPerSecond: 0,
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
} as AppSettings;

const saveButton = () => screen.getByRole('button', { name: 'Save network controls' });

beforeEach(() => {
  vi.clearAllMocks();
  vi.mocked(api.getTrackerSources).mockResolvedValue([]);
  vi.mocked(api.getCategories).mockResolvedValue([]);
  vi.mocked(api.getDesktopPreferences).mockResolvedValue(null);
  vi.mocked(api.hasSupportBundle).mockReturnValue(false);
  vi.mocked(api.hasManagedToolSupport).mockReturnValue(false);
});

describe('D-5: network settings can be saved from their own tab', () => {
  it('shows an accessible save control on the Network tab and persists the global download limit', async () => {
    const onSave = vi.fn().mockResolvedValue(undefined);
    render(<PowerSettingsPanel settings={settings} onSave={onSave} activeSection="network" />);
    fireEvent.change(screen.getByLabelText(/^Global download limit/), { target: { value: '2' } });
    fireEvent.click(saveButton());
    await waitFor(() => expect(onSave).toHaveBeenCalledWith(expect.objectContaining({
      network: expect.objectContaining({ globalDownloadLimitBytesPerSecond: 2 << 20 }),
    })));
  });

  it('shows the save control on the Direct Downloads tab and persists connection settings', async () => {
    const onSave = vi.fn().mockResolvedValue(undefined);
    render(<PowerSettingsPanel settings={settings} onSave={onSave} activeSection="direct" />);
    fireEvent.change(screen.getByLabelText('Splits'), { target: { value: '8' } });
    fireEvent.click(saveButton());
    await waitFor(() => expect(onSave).toHaveBeenCalledWith(expect.objectContaining({
      network: expect.objectContaining({ directConnections: expect.objectContaining({ split: 8 }) }),
    })));
  });

  it('keeps the save control on the Torrents tab', async () => {
    const onSave = vi.fn().mockResolvedValue(undefined);
    render(<PowerSettingsPanel settings={settings} onSave={onSave} activeSection="torrents" />);
    fireEvent.click(saveButton());
    await waitFor(() => expect(onSave).toHaveBeenCalledTimes(1));
  });

  it('does not show the network save bar on the Tracker Sources tab (sources save per row)', () => {
    render(<PowerSettingsPanel settings={settings} onSave={vi.fn()} activeSection="trackers" />);
    expect(screen.queryByRole('button', { name: 'Save network controls' })).not.toBeInTheDocument();
  });
});

describe('D-5: truthful saved / unsaved feedback', () => {
  it('marks edits as unsaved until the save succeeds', async () => {
    const onSave = vi.fn().mockResolvedValue(undefined);
    render(<PowerSettingsPanel settings={settings} onSave={onSave} activeSection="network" />);
    expect(screen.queryByText(/Unsaved changes/)).not.toBeInTheDocument();
    fireEvent.change(screen.getByLabelText('Proxy mode'), { target: { value: 'custom' } });
    expect(screen.getByText(/Unsaved changes\. They are not applied until you save\./)).toBeInTheDocument();
    fireEvent.click(saveButton());
    expect(await screen.findByText(/Settings saved\./)).toBeInTheDocument();
    expect(screen.queryByText(/Unsaved changes/)).not.toBeInTheDocument();
  });

  it('reports a rejected save as not saved and keeps the edits marked unsaved', async () => {
    const onSave = vi.fn().mockRejectedValue(new Error('proxy host is required'));
    render(<PowerSettingsPanel settings={settings} onSave={onSave} activeSection="network" />);
    fireEvent.change(screen.getByLabelText('Proxy mode'), { target: { value: 'custom' } });
    fireEvent.click(saveButton());
    expect(await screen.findByRole('alert')).toHaveTextContent('Settings were not saved: proxy host is required');
    expect(screen.getByText(/Unsaved changes/)).toBeInTheDocument();
    expect(screen.queryByText(/Settings saved\./)).not.toBeInTheDocument();
  });
});

describe('D-5: SettingsPanel tab switching', () => {
  const openSection = (label: string) => fireEvent.click(screen.getByRole('button', { name: label }));

  it('keeps unsaved Network edits when switching to another tab and back, and warns about them', async () => {
    render(<SettingsPanel settings={settings} onSave={vi.fn().mockResolvedValue(undefined)} onClose={vi.fn()} />);
    openSection('Network');
    fireEvent.change(screen.getByLabelText(/^Global download limit/), { target: { value: '2' } });
    openSection('General');
    expect(await screen.findByText(/Unsaved Network, Direct Downloads or Torrents changes/)).toBeInTheDocument();
    openSection('Network');
    expect(screen.getByLabelText(/^Global download limit/)).toHaveValue(2);
  });

  it('saves Network edits from the Network tab through the app save handler', async () => {
    const onSave = vi.fn().mockResolvedValue(undefined);
    render(<SettingsPanel settings={settings} onSave={onSave} onClose={vi.fn()} />);
    openSection('Network');
    fireEvent.change(screen.getByLabelText(/^Global download limit/), { target: { value: '2' } });
    fireEvent.click(saveButton());
    await waitFor(() => expect(onSave).toHaveBeenCalledWith(expect.objectContaining({
      network: expect.objectContaining({ globalDownloadLimitBytesPerSecond: 2 << 20 }),
    })));
  });

  it('does not offer to save network settings before settings have loaded', () => {
    render(<SettingsPanel settings={null} onSave={vi.fn()} onClose={vi.fn()} />);
    openSection('Network');
    expect(screen.getByText(/Settings have not loaded yet/)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: 'Save network controls' })).not.toBeInTheDocument();
  });
});
