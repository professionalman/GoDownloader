import { act, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { resetBackendClient, setBackendClient, type AppUpdateStatus, type BackendClient } from '../api';
import { UpdateNotice } from './UpdateNotice';

const getStatus = vi.fn<() => Promise<AppUpdateStatus>>();
const onViewUpdate = vi.fn();

function status(state: AppUpdateStatus['state'], availableVersion = '1.2.0', error?: string): AppUpdateStatus {
  return { state, currentVersion: '1.1.0', availableVersion, error };
}

const wait = (ms: number) => act(async () => void (await vi.advanceTimersByTimeAsync(ms)));

async function show(settingsOpen = false) {
  const view = render(<UpdateNotice settingsOpen={settingsOpen} onViewUpdate={onViewUpdate} />);
  await wait(0);
  return view;
}

beforeEach(() => {
  vi.useFakeTimers();
  vi.clearAllMocks();
  setBackendClient({ appUpdates: { getStatus } } as unknown as BackendClient);
});
afterEach(() => {
  vi.useRealTimers();
  resetBackendClient();
});

describe('UpdateNotice', () => {
  it.each([
    ['available', 'GoDownloader 1.2.0 is available.'],
    ['ready', 'GoDownloader 1.2.0 is ready to install.'],
  ] as const)('says that a version is %s and leads to it', async (state, text) => {
    getStatus.mockResolvedValue(status(state, '1.2.0', 'The download was interrupted.'));
    await show();
    expect(screen.getByRole('status')).toHaveTextContent(text);
    expect(screen.queryByText(/interrupted/)).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'View update' }));
    expect(onViewUpdate).toHaveBeenCalledTimes(1);
  });

  it.each(['idle', 'checking', 'up_to_date', 'downloading', 'installing', 'unsupported', 'error'] as const)(
    'shows nothing in the state %s',
    async (state) => {
      getStatus.mockResolvedValue(status(state, '1.2.0', 'No connection.'));
      const { container } = await show();
      expect(container).toBeEmptyDOMElement();
    },
  );

  it('shows nothing in the browser and when the state cannot be read', async () => {
    getStatus.mockRejectedValue(new Error('busy'));
    const first = await show();
    expect(first.container).toBeEmptyDOMElement();
    first.unmount();
    setBackendClient({} as BackendClient);
    const second = await show();
    expect(second.container).toBeEmptyDOMElement();
  });

  it('stays away after Later until there is a newer version', async () => {
    getStatus.mockResolvedValue(status('available'));
    await show();
    fireEvent.click(screen.getByRole('button', { name: 'Later' }));
    expect(screen.queryByTestId('update-notice')).toBeNull();
    getStatus.mockResolvedValue(status('ready'));
    await wait(30 * 60_000);
    expect(screen.queryByTestId('update-notice')).toBeNull();
    getStatus.mockResolvedValue(status('available', '1.3.0'));
    await wait(30 * 60_000);
    expect(screen.getByRole('status')).toHaveTextContent('GoDownloader 1.3.0 is available.');
  });

  it('reads the state at the start, after 90 seconds, every 30 minutes, on focus and when the settings close', async () => {
    getStatus.mockResolvedValue(status('up_to_date'));
    const { rerender } = await show();
    expect(getStatus).toHaveBeenCalledTimes(1);
    await wait(90_000);
    expect(getStatus).toHaveBeenCalledTimes(2);
    await wait(30 * 60_000 - 90_000);
    expect(getStatus).toHaveBeenCalledTimes(3);
    await act(async () => void window.dispatchEvent(new Event('focus')));
    expect(getStatus).toHaveBeenCalledTimes(4);

    rerender(<UpdateNotice settingsOpen onViewUpdate={onViewUpdate} />);
    await wait(0);
    getStatus.mockClear();
    rerender(<UpdateNotice settingsOpen={false} onViewUpdate={onViewUpdate} />);
    await wait(0);
    expect(getStatus).toHaveBeenCalledTimes(1);
  });
});
