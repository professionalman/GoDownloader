import { describe, expect, it, vi, beforeEach } from 'vitest';
import { render, screen, fireEvent, waitFor } from '@testing-library/react';
import { SettingsPanel } from './SettingsPanel';
import * as api from '../api';

vi.mock('../api', () => ({
  createCategory: vi.fn(),
  deleteCategory: vi.fn(),
  getCategories: vi.fn().mockResolvedValue([]),
  updateCategory: vi.fn(),
  getDesktopPreferences: vi.fn(),
  setCloseToTray: vi.fn(),
  setAutostart: vi.fn(),
  setKeepAwake: vi.fn(),
  setNotifications: vi.fn(),
  hasSupportBundle: vi.fn(),
  hasBrowserConnections: () => false,
  exportSupportBundle: vi.fn(),
}));

describe('SettingsPanel Desktop Preferences Integration', () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  const defaultProps = {
    settings: {
      queue: { maxConcurrentDownloads: 3 },
      storage: {
        defaultDownloadDirectory: 'C:\\Downloads',
        effectiveDefaultDownloadDirectory: 'C:\\Downloads',
        temporaryDirectory: 'C:\\Temp',
        effectiveTemporaryDirectory: 'C:\\Temp',
        minimumFreeSpaceBytes: 1073741824,
        effectiveMinimumFreeSpaceBytes: 1073741824,
        defaultConflictPolicy: 'rename' as const,
        effectiveDefaultConflictPolicy: 'rename' as const,
        overrides: {
          defaultDownloadDirectory: false,
          temporaryDirectory: false,
          minimumFreeSpaceBytes: false,
          defaultConflictPolicy: false,
        },
      },
      network: {
        globalDownloadLimitBytesPerSecond: 0,
        proxy: { mode: 'disabled' as const },
        userAgent: '',
        httpHeaders: [],
        retryPolicy: { maxAttempts: 3, retryWaitSeconds: 5 },
        timeoutPolicy: { connectTimeoutSeconds: 30, requestTimeoutSeconds: 60 },
        directConnections: { split: 5, maxConnectionsPerServer: 1, minSplitSizeBytes: 20971520 },
      },
      torrent: {
        downloadLimitBytesPerSecond: 0,
        uploadLimitBytesPerSecond: 0,
        seedingPolicy: { mode: 'none' as const },
        applyTrackerSubscriptionsToNewTorrents: false,
        manageQBitGlobalNetworkSettings: false,
      },
    },
    onSave: vi.fn().mockResolvedValue(undefined),
    onClose: vi.fn(),
  };

  it('hides desktop integration controls in browser mode (getDesktopPreferences returns null)', async () => {
    vi.mocked(api.getDesktopPreferences).mockResolvedValue(null);

    render(<SettingsPanel {...defaultProps} />);

    await waitFor(() => {
      expect(api.getDesktopPreferences).toHaveBeenCalled();
    });

    // In browser mode, desktop-specific controls should not be rendered
    expect(screen.queryByText('Desktop Integration')).not.toBeInTheDocument();
    expect(screen.queryByLabelText('Close to tray')).not.toBeInTheDocument();
    expect(screen.queryByLabelText('Start GoDownloader with Windows')).not.toBeInTheDocument();
    expect(screen.queryByLabelText('Keep the PC awake while something is downloaded')).not.toBeInTheDocument();
  });

  it('hides desktop integration controls if getDesktopPreferences resolves undefined', async () => {
    vi.mocked(api.getDesktopPreferences).mockResolvedValue(undefined as any);

    render(<SettingsPanel {...defaultProps} />);

    await waitFor(() => {
      expect(api.getDesktopPreferences).toHaveBeenCalled();
    });

    expect(screen.queryByText('Desktop Integration')).not.toBeInTheDocument();
    expect(screen.queryByLabelText('Close to tray')).not.toBeInTheDocument();
    expect(screen.queryByLabelText('Start GoDownloader with Windows')).not.toBeInTheDocument();
  });

  it('renders desktop controls with correct initial state when desktop preferences are available', async () => {
    vi.mocked(api.getDesktopPreferences).mockResolvedValue({
      closeToTray: true,
      autostartEnabled: false,
      keepAwake: false,
      notifications: true,
    });

    render(<SettingsPanel {...defaultProps} />);

    await waitFor(() => {
      expect(screen.getByText('Desktop Integration')).toBeInTheDocument();
    });

    const closeToTray = screen.getByLabelText('Close to tray') as HTMLInputElement;
    const autostart = screen.getByLabelText('Start GoDownloader with Windows') as HTMLInputElement;

    expect(closeToTray).toBeChecked();
    expect(autostart).not.toBeChecked();
  });

  it('updates close-to-tray preference successfully when toggled', async () => {
    vi.mocked(api.getDesktopPreferences).mockResolvedValue({
      closeToTray: true,
      autostartEnabled: false,
      keepAwake: false,
      notifications: true,
    });
    vi.mocked(api.setCloseToTray).mockResolvedValue({
      closeToTray: false,
      autostartEnabled: false,
      keepAwake: false,
      notifications: true,
    });

    render(<SettingsPanel {...defaultProps} />);

    await waitFor(() => {
      expect(screen.getByLabelText('Close to tray')).toBeInTheDocument();
    });

    const closeToTray = screen.getByLabelText('Close to tray') as HTMLInputElement;
    fireEvent.click(closeToTray);

    await waitFor(() => {
      expect(api.setCloseToTray).toHaveBeenCalledWith(false);
      expect(closeToTray).not.toBeChecked();
    });
  });

  it('displays error message when close-to-tray update fails', async () => {
    vi.mocked(api.getDesktopPreferences).mockResolvedValue({
      closeToTray: true,
      autostartEnabled: false,
      keepAwake: false,
      notifications: true,
    });
    vi.mocked(api.setCloseToTray).mockRejectedValue(new Error('Failed to persist setting to database'));

    render(<SettingsPanel {...defaultProps} />);

    await waitFor(() => {
      expect(screen.getByLabelText('Close to tray')).toBeInTheDocument();
    });

    const closeToTray = screen.getByLabelText('Close to tray') as HTMLInputElement;
    fireEvent.click(closeToTray);

    await waitFor(() => {
      expect(screen.getByRole('alert')).toHaveTextContent('Failed to persist setting to database');
    });
  });

  it('enables autostart and updates UI when toggled ON', async () => {
    vi.mocked(api.getDesktopPreferences).mockResolvedValue({
      closeToTray: true,
      autostartEnabled: false,
      keepAwake: false,
      notifications: true,
    });
    vi.mocked(api.setAutostart).mockResolvedValue({
      closeToTray: true,
      autostartEnabled: true,
      keepAwake: false,
      notifications: true,
    });

    render(<SettingsPanel {...defaultProps} />);

    await waitFor(() => {
      expect(screen.getByLabelText('Start GoDownloader with Windows')).toBeInTheDocument();
    });

    const autostart = screen.getByLabelText('Start GoDownloader with Windows') as HTMLInputElement;
    fireEvent.click(autostart);

    await waitFor(() => {
      expect(api.setAutostart).toHaveBeenCalledWith(true);
      expect(autostart).toBeChecked();
    });
  });

  it('disables autostart when toggled OFF', async () => {
    vi.mocked(api.getDesktopPreferences).mockResolvedValue({
      closeToTray: true,
      autostartEnabled: true,
      keepAwake: false,
      notifications: true,
    });
    vi.mocked(api.setAutostart).mockResolvedValue({
      closeToTray: true,
      autostartEnabled: false,
      keepAwake: false,
      notifications: true,
    });

    render(<SettingsPanel {...defaultProps} />);

    await waitFor(() => {
      expect(screen.getByLabelText('Start GoDownloader with Windows')).toBeInTheDocument();
    });

    const autostart = screen.getByLabelText('Start GoDownloader with Windows') as HTMLInputElement;
    expect(autostart).toBeChecked();
    fireEvent.click(autostart);

    await waitFor(() => {
      expect(api.setAutostart).toHaveBeenCalledWith(false);
      expect(autostart).not.toBeChecked();
    });
  });

  it('displays error and rolls back / stays truthful when autostart fails', async () => {
    vi.mocked(api.getDesktopPreferences).mockResolvedValue({
      closeToTray: true,
      autostartEnabled: false,
      keepAwake: false,
      notifications: true,
    });
    vi.mocked(api.setAutostart).mockRejectedValue(new Error('Access is denied to registry'));

    render(<SettingsPanel {...defaultProps} />);

    await waitFor(() => {
      expect(screen.getByLabelText('Start GoDownloader with Windows')).toBeInTheDocument();
    });

    const autostart = screen.getByLabelText('Start GoDownloader with Windows') as HTMLInputElement;
    fireEvent.click(autostart);

    await waitFor(() => {
      expect(screen.getByRole('alert')).toHaveTextContent('Access is denied to registry');
      expect(autostart).not.toBeChecked();
    });
  });

  it('keeps the PC awake or not, saved at once', async () => {
    const prefs = { closeToTray: true, autostartEnabled: false, keepAwake: true, notifications: true };
    vi.mocked(api.getDesktopPreferences).mockResolvedValue(prefs);
    vi.mocked(api.setKeepAwake).mockResolvedValue({ ...prefs, keepAwake: false });
    render(<SettingsPanel {...defaultProps} />);

    const keepAwake = await screen.findByRole('checkbox', { name: 'Keep the PC awake while something is downloaded' });
    expect(keepAwake).toBeChecked();
    expect(keepAwake).toHaveAccessibleDescription(
      'Only while it is plugged in. The screen may still turn off. When everything is finished, Windows puts the PC to sleep as usual.',
    );
    fireEvent.click(keepAwake);
    await waitFor(() => expect(keepAwake).not.toBeChecked());
    expect(api.setKeepAwake).toHaveBeenCalledExactlyOnceWith(false);
    expect(defaultProps.onSave).not.toHaveBeenCalled();
    expect(screen.queryByRole('button', { name: 'Save changes' })).toBeNull();
    expect(screen.getByLabelText('Close to tray')).toBeChecked();
  });

  it('switches the notifications off and on, saved at once', async () => {
    const prefs = { closeToTray: true, autostartEnabled: false, keepAwake: true, notifications: true };
    vi.mocked(api.getDesktopPreferences).mockResolvedValue(prefs);
    vi.mocked(api.setNotifications).mockImplementation(async (notifications) => ({ ...prefs, notifications }));
    render(<SettingsPanel {...defaultProps} />);

    const notifications = await screen.findByRole('checkbox', { name: 'Show a notification when a download ends' });
    expect(notifications).toBeChecked();
    expect(notifications).toHaveAccessibleDescription(
      'Windows tells you when a download is finished or has stopped, unless you are looking at GoDownloader.',
    );
    fireEvent.click(notifications);
    await waitFor(() => expect(notifications).not.toBeChecked());
    fireEvent.click(notifications);
    await waitFor(() => expect(notifications).toBeChecked());
    expect(vi.mocked(api.setNotifications).mock.calls).toEqual([[false], [true]]);
    expect(defaultProps.onSave).not.toHaveBeenCalled();
  });

  it('says why the PC cannot be kept awake and shows what is really set', async () => {
    vi.mocked(api.getDesktopPreferences).mockResolvedValue({ closeToTray: true, autostartEnabled: false, keepAwake: false, notifications: true });
    vi.mocked(api.setKeepAwake).mockRejectedValue(new Error('The setting could not be stored.'));
    render(<SettingsPanel {...defaultProps} />);

    const keepAwake = await screen.findByLabelText('Keep the PC awake while something is downloaded');
    fireEvent.click(keepAwake);
    expect(await screen.findByRole('alert')).toHaveTextContent('The setting could not be stored.');
    expect(keepAwake).not.toBeChecked();
  });

  it('supports keyboard interaction on checkboxes and Escape key for dismissal', async () => {
    vi.mocked(api.getDesktopPreferences).mockResolvedValue({
      closeToTray: true,
      autostartEnabled: false,
      keepAwake: false,
      notifications: true,
    });

    render(<SettingsPanel {...defaultProps} />);

    await waitFor(() => {
      expect(screen.getByLabelText('Close to tray')).toBeInTheDocument();
    });

    const closeToTray = screen.getByLabelText('Close to tray');
    closeToTray.focus();
    expect(closeToTray).toHaveFocus();

    // Escape dismissal
    fireEvent.keyDown(window, { key: 'Escape' });
    expect(defaultProps.onClose).toHaveBeenCalled();
  });
});

describe('SettingsPanel Diagnostics Section', () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  const defaultProps = {
    settings: {
      queue: { maxConcurrentDownloads: 3 },
      storage: {
        defaultDownloadDirectory: 'C:\\Downloads',
        effectiveDefaultDownloadDirectory: 'C:\\Downloads',
        temporaryDirectory: 'C:\\Temp',
        effectiveTemporaryDirectory: 'C:\\Temp',
        minimumFreeSpaceBytes: 1073741824,
        effectiveMinimumFreeSpaceBytes: 1073741824,
        defaultConflictPolicy: 'rename' as const,
        effectiveDefaultConflictPolicy: 'rename' as const,
        overrides: {
          defaultDownloadDirectory: false,
          temporaryDirectory: false,
          minimumFreeSpaceBytes: false,
          defaultConflictPolicy: false,
        },
      },
      network: {
        globalDownloadLimitBytesPerSecond: 0,
        proxy: { mode: 'disabled' as const },
        userAgent: '',
        httpHeaders: [],
        retryPolicy: { maxAttempts: 3, retryWaitSeconds: 5 },
        timeoutPolicy: { connectTimeoutSeconds: 30, requestTimeoutSeconds: 60 },
        directConnections: { split: 5, maxConnectionsPerServer: 1, minSplitSizeBytes: 20971520 },
      },
      torrent: {
        downloadLimitBytesPerSecond: 0,
        uploadLimitBytesPerSecond: 0,
        seedingPolicy: { mode: 'none' as const },
        applyTrackerSubscriptionsToNewTorrents: false,
        manageQBitGlobalNetworkSettings: false,
      },
    },
    onSave: vi.fn().mockResolvedValue(undefined),
    onClose: vi.fn(),
  };

  it('hides Diagnostics tab when supportBundle is not supported (browser mode)', () => {
    vi.mocked(api.hasSupportBundle).mockReturnValue(false);

    render(<SettingsPanel {...defaultProps} />);

    expect(screen.queryByRole('button', { name: /diagnostics/i })).not.toBeInTheDocument();
    expect(screen.queryByText('Diagnostic Support Bundle')).not.toBeInTheDocument();
  });

  it('renders Diagnostics tab when supportBundle is supported (desktop mode)', () => {
    vi.mocked(api.hasSupportBundle).mockReturnValue(true);

    render(<SettingsPanel {...defaultProps} />);

    expect(screen.getByRole('button', { name: /diagnostics/i })).toBeInTheDocument();
  });

  it('navigates to Diagnostics section and displays privacy description and export button', () => {
    vi.mocked(api.hasSupportBundle).mockReturnValue(true);

    render(<SettingsPanel {...defaultProps} />);

    const diagTab = screen.getByRole('button', { name: /diagnostics/i });
    fireEvent.click(diagTab);

    expect(screen.getByText('Diagnostic Support Bundle')).toBeInTheDocument();
    expect(screen.getByText(/Creates a diagnostic archive containing runtime and configuration facts/)).toBeInTheDocument();
    expect(screen.getByText(/It does not include download URLs, downloaded file names, personal paths/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Export Support Bundle' })).toBeInTheDocument();
  });

  it('handles successful bundle export and displays filename only', async () => {
    vi.mocked(api.hasSupportBundle).mockReturnValue(true);
    vi.mocked(api.exportSupportBundle).mockResolvedValue({
      status: 'saved',
      fileName: 'godownloader-support-20261003.zip',
    });

    render(<SettingsPanel {...defaultProps} />);

    fireEvent.click(screen.getByRole('button', { name: /diagnostics/i }));
    const exportBtn = screen.getByRole('button', { name: 'Export Support Bundle' });

    fireEvent.click(exportBtn);

    await waitFor(() => {
      expect(api.exportSupportBundle).toHaveBeenCalledTimes(1);
    });

    await waitFor(() => {
      expect(screen.getByText(/godownloader-support-20261003\.zip/)).toBeInTheDocument();
    });

    // Ensure full path is never displayed
    expect(screen.queryByText(/C:\\/)).not.toBeInTheDocument();
  });

  it('handles user cancellation without error styling or alert role', async () => {
    vi.mocked(api.hasSupportBundle).mockReturnValue(true);
    vi.mocked(api.exportSupportBundle).mockResolvedValue({
      status: 'cancelled',
    });

    render(<SettingsPanel {...defaultProps} />);

    fireEvent.click(screen.getByRole('button', { name: /diagnostics/i }));
    const exportBtn = screen.getByRole('button', { name: 'Export Support Bundle' });

    fireEvent.click(exportBtn);

    await waitFor(() => {
      expect(screen.getByText('Support bundle export was cancelled.')).toBeInTheDocument();
    });

    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  });

  it('handles export error and displays accessible alert', async () => {
    vi.mocked(api.hasSupportBundle).mockReturnValue(true);
    vi.mocked(api.exportSupportBundle).mockRejectedValue(new Error('Native dialog failed'));

    render(<SettingsPanel {...defaultProps} />);

    fireEvent.click(screen.getByRole('button', { name: /diagnostics/i }));
    const exportBtn = screen.getByRole('button', { name: 'Export Support Bundle' });

    fireEvent.click(exportBtn);

    await waitFor(() => {
      expect(screen.getByRole('alert')).toHaveTextContent('Native dialog failed');
    });
  });
});
