import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { AppSettings, DirectEngine, JobCapabilities } from '../../types';
import * as api from '../../api';
import { DownloadForm, type DownloadFormProps } from './DownloadForm';

vi.mock('../../api', async () => {
  const actual = await vi.importActual<typeof import('../../api')>('../../api');
  return { ...actual, getCategories: vi.fn(), resolveCapabilities: vi.fn() };
});

const ALL = [
  'pause', 'resume', 'cancel', 'retry', 'downloadLimit', 'uploadLimit', 'proxy', 'userAgent',
  'customHeaders', 'retryPolicy', 'timeoutPolicy', 'connections', 'fileSelection', 'trackers', 'seedingPolicy',
] as const;

/** Like the backend: only plain web links have a choice, and aria2 knows only HTTP proxies. */
function answer(links: string | string[], engine?: DirectEngine): JobCapabilities {
  const result = Object.fromEntries(ALL.map((key) => [key, { supported: true, mutableNow: true }])) as unknown as JobCapabilities;
  result.proxy.supportedProtocols = engine === 'aria2' ? ['http'] : ['http', 'https', 'socks5'];
  const directLinks = [links].flat().filter((link) => link.startsWith('https://e.com/')).length;
  return directLinks ? { ...result, directLinks } : result;
}

const settingsWith = (directEngine: DirectEngine, proxy: 'disabled' | 'system' = 'disabled') =>
  ({ network: { directEngine, proxy: { mode: proxy }, retryPolicy: {}, timeoutPolicy: {} } }) as unknown as AppSettings;

const box = () => screen.getByPlaceholderText(/^Paste (a|download) URL/);
const start = () => fireEvent.click(screen.getByRole('button', { name: /Start/ }));
const choice = () => screen.findByLabelText('Download engine', {}, { timeout: 5000 });

function open(links: string, settings: AppSettings = settingsWith('')) {
  const onSubmit = vi.fn<DownloadFormProps['onSubmit']>().mockResolvedValue({ failures: [] });
  const view = render(<DownloadForm onSubmit={onSubmit} settings={settings} />);
  if (links.includes('\n')) fireEvent.paste(box(), { clipboardData: { getData: () => links } });
  else fireEvent.change(box(), { target: { value: links } });
  fireEvent.click(screen.getByTitle('Toggle download options'));
  return { onSubmit, ...view };
}

beforeEach(() => {
  vi.clearAllMocks();
  vi.mocked(api.getCategories).mockResolvedValue([]);
  vi.mocked(api.resolveCapabilities).mockImplementation(async (links, engine) => answer(links, engine));
});

describe('the engine of one download', () => {
  it('is the one in the settings until the user chooses another one', async () => {
    const { onSubmit, rerender } = open('https://e.com/a.zip', settingsWith('aria2'));
    expect(await choice()).toHaveValue('aria2');
    start();
    await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(1));
    expect(onSubmit.mock.calls[0][9]).toBeUndefined();

    rerender(<DownloadForm onSubmit={onSubmit} settings={settingsWith('')} />);
    fireEvent.change(box(), { target: { value: 'https://e.com/b.zip' } });
    expect(await choice()).toHaveValue('native_http');
    expect(await choice()).toHaveAccessibleDescription('GoDownloader loads the file itself. Nothing else is needed.');
    fireEvent.change(await choice(), { target: { value: 'aria2' } });
    expect(await choice()).toHaveAccessibleDescription(
      'aria2 has to be installed and running. It works only with HTTP proxies, and an expired link cannot be replaced later.',
    );
    await waitFor(() => expect(api.resolveCapabilities).toHaveBeenLastCalledWith(['https://e.com/b.zip'], 'aria2'), { timeout: 5000 });
    start();
    await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(2));
    expect(onSubmit.mock.calls[1][9]).toBe('aria2');
  });

  it('counts for one start only', async () => {
    const { onSubmit, rerender } = open('https://e.com/a.zip\nhttps://e.com/b.zip');
    fireEvent.change(await choice(), { target: { value: 'aria2' } });
    onSubmit.mockResolvedValueOnce({ failures: [{ index: 1, source: 'https://e.com/b.zip', message: 'No.' }] });
    start();
    await waitFor(() => expect(box()).toHaveValue('https://e.com/b.zip'));
    start(); // the link that was refused keeps the choice
    await waitFor(() => expect(box()).toHaveValue(''));
    fireEvent.change(box(), { target: { value: 'https://e.com/c.zip' } });
    start();
    await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(3));
    expect(onSubmit.mock.calls.map((call) => call[9])).toEqual(['aria2', 'aria2', undefined]);

    // The settings count again, also when they change now.
    rerender(<DownloadForm onSubmit={onSubmit} settings={settingsWith('aria2')} />);
    await waitFor(() => expect(box()).toHaveValue(''));
    fireEvent.change(box(), { target: { value: 'https://e.com/d.zip' } });
    expect(await choice()).toHaveValue('aria2');
  });

  it('does not count for other links after the box was emptied', async () => {
    const { onSubmit } = open('https://e.com/a.zip');
    fireEvent.change(await choice(), { target: { value: 'aria2' } });
    onSubmit.mockRejectedValueOnce(new Error('aria2 does not use this proxy.'));
    start();
    await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(box()).toBeEnabled());
    fireEvent.change(box(), { target: { value: '' } });
    fireEvent.change(box(), { target: { value: 'https://e.com/b.zip' } });
    expect(await choice()).toHaveValue('native_http');
    start();
    await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(2));
    expect(onSubmit.mock.calls[1][9]).toBeUndefined();
  });

  it('is not offered for links that have only one', async () => {
    open('ftp://e.com/a.zip');
    await waitFor(() => expect(api.resolveCapabilities).toHaveBeenCalled(), { timeout: 5000 });
    fireEvent.click(screen.getByRole('button', { name: 'Show advanced options' }));
    await screen.findByLabelText('Proxy mode', {}, { timeout: 5000 });
    expect(screen.queryByLabelText('Download engine')).not.toBeInTheDocument();
  });

  it('says for how many of several links it counts', async () => {
    open('https://e.com/1\nmagnet:?xt=urn:btih:abc\nhttps://e.com/2');
    expect(await choice()).toHaveAccessibleDescription(/Used for 2 of 3 links\. The others need their own engine\.$/);
  });

  it('keeps a proxy that aria2 cannot use from being lost', async () => {
    const { onSubmit } = open('https://e.com/a.zip', settingsWith('', 'system'));
    fireEvent.change(await choice(), { target: { value: 'aria2' } });
    expect(await choice()).toHaveAccessibleDescription(/aria2 does not use the proxy that is set in Windows\.$/);

    fireEvent.click(screen.getByRole('button', { name: 'Show advanced options' }));
    fireEvent.change(await screen.findByLabelText('Proxy mode', {}, { timeout: 5000 }), { target: { value: 'custom' } });
    expect(await choice()).not.toHaveAccessibleDescription(/set in Windows/);
    fireEvent.change(await choice(), { target: { value: 'native_http' } });
    await waitFor(() => expect(screen.getByRole('option', { name: 'SOCKS5' })).toBeInTheDocument(), { timeout: 5000 });
    fireEvent.change(screen.getByLabelText('Proxy protocol'), { target: { value: 'socks5' } });
    fireEvent.change(screen.getByLabelText('Proxy host'), { target: { value: 'p.local' } });
    fireEvent.change(screen.getByLabelText('Proxy port'), { target: { value: '1080' } });
    fireEvent.change(await choice(), { target: { value: 'aria2' } });
    start(); // before the answer for aria2 is there
    expect(await screen.findByRole('alert')).toHaveTextContent('SOCKS5 proxies do not work for these links.');
    expect(onSubmit).not.toHaveBeenCalled();
  });
});
