import { act, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { resetBackendClient, setBackendClient, type AppUpdateStatus, type BackendClient } from '../api';
import { UpdatePanel } from './UpdatePanel';

function client(ops: Partial<NonNullable<BackendClient['appUpdates']>> | undefined): BackendClient {
  return { appUpdates: ops } as unknown as BackendClient;
}

const base: AppUpdateStatus = { state: 'idle', currentVersion: '0.9.1' };

afterEach(() => {
  vi.useRealTimers();
  resetBackendClient();
});

describe('UpdatePanel', () => {
  it('renders nothing without update support (web mode)', () => {
    setBackendClient(client(undefined));
    const { container } = render(<UpdatePanel />);
    expect(container).toBeEmptyDOMElement();
  });

  it('checks, downloads and installs an update', async () => {
    const ops = {
      getStatus: vi.fn().mockResolvedValue(base),
      check: vi.fn().mockResolvedValue({ ...base, state: 'available', availableVersion: '0.9.2', notes: 'Faster downloads', total: 2 << 20 }),
      download: vi.fn().mockResolvedValue({ ...base, state: 'ready', availableVersion: '0.9.2', downloaded: 2 << 20, total: 2 << 20 }),
      install: vi.fn().mockResolvedValue(undefined),
    };
    setBackendClient(client(ops));
    render(<UpdatePanel />);
    await screen.findByText('GoDownloader 0.9.1');
    fireEvent.click(screen.getByRole('button', { name: 'Check for updates' }));
    expect(await screen.findByText('Version 0.9.2 is available.')).toBeInTheDocument();
    expect(screen.getByText('Faster downloads')).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Download update' }));
    await screen.findByRole('button', { name: 'Install and restart' });
    expect(screen.getByText(/GoDownloader closes and starts again\. File downloads continue where they stopped; video downloads start again from the beginning\./)).toBeInTheDocument();
    fireEvent.click(screen.getByRole('button', { name: 'Install and restart' }));
    await waitFor(() => expect(ops.install).toHaveBeenCalledTimes(1));
    expect(await screen.findByText(/restarts by itself/)).toBeInTheDocument();
  });

  it('shows why updates are unavailable and the last result', async () => {
    setBackendClient(client({
      getStatus: vi.fn().mockResolvedValue({
        ...base,
        state: 'unsupported',
        reason: 'Updates are available in released builds only.',
        lastResult: { from: '0.9.1', to: '0.9.2', outcome: 'rolled_back', reason: 'the installer failed (exit code 2)', at: '' },
      }),
    }));
    render(<UpdatePanel />);
    expect(await screen.findByText('Updates are available in released builds only.')).toBeInTheDocument();
    expect(screen.getByTestId('update-last-result')).toHaveTextContent('version 0.9.1 was restored');
    expect(screen.queryByRole('button', { name: 'Check for updates' })).not.toBeInTheDocument();
  });

  it('shows updated and failed results and a check error', async () => {
    const check = vi.fn().mockRejectedValue(new Error('offline'));
    setBackendClient(client({
      getStatus: vi.fn().mockResolvedValue({ ...base, state: 'up_to_date', lastResult: { from: '0.9.0', to: '0.9.1', outcome: 'updated', at: '' } }),
      check,
    }));
    const { unmount } = render(<UpdatePanel />);
    expect(await screen.findByText('You have the latest version.')).toBeInTheDocument();
    expect(screen.getByTestId('update-last-result')).toHaveTextContent('Updated from 0.9.0 to 0.9.1.');
    fireEvent.click(screen.getByRole('button', { name: 'Check for updates' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('offline');
    unmount();

    setBackendClient(client({
      getStatus: vi.fn().mockResolvedValue({ ...base, state: 'error', error: 'GitHub answered 503', lastResult: { from: '0.9.1', to: '0.9.2', outcome: 'failed', reason: 'GoDownloader did not close', at: '' } }),
    }));
    render(<UpdatePanel />);
    expect(await screen.findByRole('alert')).toHaveTextContent('GitHub answered 503');
    expect(screen.getByTestId('update-last-result')).toHaveTextContent('was not installed: GoDownloader did not close.');
  });

  it('polls while downloading and reports a failed install', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const getStatus = vi.fn()
      .mockResolvedValueOnce({ ...base, state: 'downloading', availableVersion: '0.9.2', downloaded: 1 << 20, total: 4 << 20 })
      .mockResolvedValue({ ...base, state: 'ready', availableVersion: '0.9.2' });
    setBackendClient(client({
      getStatus,
      install: vi.fn().mockRejectedValue(new Error('no verified update is ready')),
    }));
    render(<UpdatePanel />);
    expect(await screen.findByRole('status', undefined, { timeout: 5000 })).toHaveTextContent('Downloading…');
    expect(screen.getByText('1.0 MB of 4.0 MB')).toBeInTheDocument();
    await act(async () => {
      vi.advanceTimersByTime(1100);
    });
    fireEvent.click(await screen.findByRole('button', { name: 'Install and restart' }, { timeout: 5000 }));
    expect(await screen.findByRole('alert', undefined, { timeout: 5000 })).toHaveTextContent('no verified update is ready');
  });

  it('says at once that the download started', async () => {
    let finish!: (status: AppUpdateStatus) => void;
    setBackendClient(client({
      getStatus: vi.fn().mockResolvedValue({ ...base, state: 'available', availableVersion: '0.9.2' }),
      download: vi.fn(() => new Promise<AppUpdateStatus>((resolve) => { finish = resolve; })),
    }));
    render(<UpdatePanel />);
    fireEvent.click(await screen.findByRole('button', { name: 'Download update' }));
    expect(screen.getByRole('status')).toHaveTextContent('Downloading…');
    await act(async () => finish({ ...base, state: 'ready', availableVersion: '0.9.2' }));
    expect(screen.getByRole('button', { name: 'Install and restart' })).toBeInTheDocument();
  });

  it.each([
    ['available', 'Download update', 'The download was interrupted. Try again.'],
    ['ready', 'Install and restart', 'The installer could not be started.'],
  ] as const)('shows once why the last attempt failed and offers it again (%s)', async (state, button, problem) => {
    const failed = { ...base, state, availableVersion: '0.9.2', error: problem };
    const attempt = vi.fn().mockRejectedValue(new Error(problem));
    setBackendClient(client({ getStatus: vi.fn().mockResolvedValue(failed), download: attempt, install: attempt }));
    render(<UpdatePanel />);
    expect(await screen.findByRole('alert')).toHaveTextContent(problem);
    fireEvent.click(screen.getByRole('button', { name: button }));
    await waitFor(() => expect(attempt).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(screen.getByRole('button', { name: button })).toBeEnabled());
    expect(screen.getAllByText(problem)).toHaveLength(1);
  });
});
