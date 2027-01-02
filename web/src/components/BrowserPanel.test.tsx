import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { resetBackendClient, setBackendClient, type BackendClient, type BrowserSettings } from '../api';
import { BrowserPanel } from './BrowserPanel';
import { SettingsPanel } from './SettingsPanel';

const folder = 'C:\\Users\\me\\AppData\\Roaming\\GoDownloader\\browser\\extension';

function state(...connected: string[]): BrowserSettings {
  return {
    extensionFolder: folder,
    browsers: [
      { id: 'chrome', name: 'Google Chrome', connected: connected.includes('chrome') },
      { id: 'edge', name: 'Microsoft Edge', connected: connected.includes('edge') },
      { id: 'chromium', name: 'Brave and other Chromium browsers', connected: connected.includes('chromium') },
    ],
  };
}

function useBrowsers(ops: Partial<NonNullable<BackendClient['browsers']>>) {
  setBackendClient({
    categories: { getCategories: async () => [] },
    browsers: { getSettings: async () => state(), ...ops },
  } as unknown as BackendClient);
}

afterEach(() => {
  resetBackendClient();
  vi.unstubAllGlobals();
});

describe('Settings > Browser', () => {
  it('is there only in the desktop program', () => {
    setBackendClient({ categories: { getCategories: async () => [] } } as unknown as BackendClient);
    const { unmount } = render(<SettingsPanel settings={null} onSave={async () => {}} onClose={() => {}} />);
    expect(screen.queryByRole('button', { name: 'Browser' })).not.toBeInTheDocument();
    unmount();

    useBrowsers({});
    render(<SettingsPanel settings={null} onSave={async () => {}} onClose={() => {}} />);
    fireEvent.click(screen.getByRole('button', { name: 'Browser' }));
    expect(screen.getByRole('heading', { name: 'Browser' })).toBeInTheDocument();
  });

  it('says why downloads stay in the browser', async () => {
    useBrowsers({ getSettings: async () => ({ ...state('edge'), secretHeader: true }) });
    const { unmount } = render(<BrowserPanel />);
    expect(await screen.findByText(/a secret header is set in Settings > Network/)).toBeInTheDocument();
    unmount();

    useBrowsers({ getSettings: async () => state('edge') });
    render(<BrowserPanel />);
    expect(await screen.findByText(/takes over the files/)).toBeInTheDocument();
    expect(screen.queryByText(/a secret header is set/)).not.toBeInTheDocument();
  });

  it('connects a browser and then explains how to add the extension', async () => {
    const setConnected = vi.fn(async (id: string, on: boolean) => state(...(on ? [id] : [])));
    useBrowsers({ setConnected });
    render(<BrowserPanel />);
    const edge = await screen.findByRole('checkbox', { name: 'Microsoft Edge' });
    expect(edge).not.toBeChecked();
    expect(screen.queryByText('Add the extension to your browser')).not.toBeInTheDocument();

    fireEvent.click(edge);
    expect(await screen.findByText('edge://extensions')).toBeInTheDocument();
    expect(setConnected).toHaveBeenCalledWith('edge', true);
    expect(screen.getByRole('checkbox', { name: 'Microsoft Edge' })).toBeChecked();
    expect(screen.queryByText('chrome://extensions')).not.toBeInTheDocument();
    expect(screen.getByText(folder)).toBeInTheDocument();
    expect(screen.getByText(/takes over the files that you download in this browser.*To turn this off/)).toBeInTheDocument();

    fireEvent.click(screen.getByRole('checkbox', { name: 'Microsoft Edge' }));
    await waitFor(() => expect(screen.queryByText('edge://extensions')).not.toBeInTheDocument());
    expect(setConnected).toHaveBeenLastCalledWith('edge', false);
  });

  it('copies the folder and shows it', async () => {
    const writeText = vi.fn(async () => {});
    vi.stubGlobal('navigator', { clipboard: { writeText } });
    const openExtensionFolder = vi.fn(async () => {});
    useBrowsers({ getSettings: async () => state('chrome'), openExtensionFolder });
    render(<BrowserPanel />);
    fireEvent.click(await screen.findByRole('button', { name: 'Copy the folder' }));
    expect(await screen.findByText('Copied')).toBeInTheDocument();
    expect(writeText).toHaveBeenCalledWith(folder);
    fireEvent.click(screen.getByRole('button', { name: 'Show the folder' }));
    await waitFor(() => expect(openExtensionFolder).toHaveBeenCalledOnce());
    expect(screen.getByText(/Microsoft Edge also accepts/)).toBeInTheDocument();
  });

  it('keeps the switch as it was when the change fails', async () => {
    useBrowsers({ setConnected: async () => { throw new Error('The connection could not be changed.'); } });
    render(<BrowserPanel />);
    fireEvent.click(await screen.findByRole('checkbox', { name: 'Google Chrome' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('The connection could not be changed.');
    expect(screen.getByRole('checkbox', { name: 'Google Chrome' })).not.toBeChecked();
  });
});
