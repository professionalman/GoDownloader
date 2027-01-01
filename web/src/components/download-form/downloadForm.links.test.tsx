import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { AppSettings, JobCapabilities } from '../../types';
import * as api from '../../api';
import { DownloadForm, type DownloadFormProps } from './DownloadForm';

vi.mock('../../api', async () => {
  const actual = await vi.importActual<typeof import('../../api')>('../../api');
  return { ...actual, getCategories: vi.fn(), resolveCapabilities: vi.fn() };
});

const MIB = 1024 * 1024;

function caps(protocols: string[] = ['http', 'https', 'socks5'], unsupported: Array<Exclude<keyof JobCapabilities, 'directLinks'>> = []): JobCapabilities {
  const keys: Array<Exclude<keyof JobCapabilities, 'directLinks'>> = [
    'pause', 'resume', 'cancel', 'retry', 'downloadLimit', 'uploadLimit', 'proxy', 'userAgent',
    'customHeaders', 'retryPolicy', 'timeoutPolicy', 'connections', 'fileSelection', 'trackers', 'seedingPolicy',
  ];
  const result = {} as JobCapabilities;
  for (const key of keys) {
    const supported = !unsupported.includes(key);
    result[key] = { supported, mutableNow: supported };
  }
  result.proxy.supportedProtocols = protocols;
  return result;
}

const settings: AppSettings = {
  storage: {
    defaultDownloadDirectory: 'C:\\D',
    temporaryDirectory: 'C:\\T',
    minimumFreeSpaceBytes: 0,
    defaultConflictPolicy: 'overwrite',
  },
  network: {
    globalDownloadLimitBytesPerSecond: 0,
    proxy: { mode: 'custom', protocol: 'socks5', host: 'proxy.local', port: 1080, username: 'me' },
    userAgent: '',
    httpHeaders: [],
    retryPolicy: { maxAttempts: 7, retryWaitSeconds: 11 },
    timeoutPolicy: { connectTimeoutSeconds: 21, requestTimeoutSeconds: 0 },
    directConnections: { split: 8, maxConnectionsPerServer: 2, minSplitSizeBytes: 1_572_865 },
  },
};

const smallBox = () => screen.getByPlaceholderText(/Paste a URL or magnet link/);
const largeBox = () => screen.getByPlaceholderText(/one per line/);
const start = () => fireEvent.click(screen.getByRole('button', { name: /Start/ }));
const paste = (element: HTMLElement, text: string) =>
  fireEvent.paste(element, { clipboardData: { getData: () => text } });

function renderForm(props: Partial<DownloadFormProps> = {}) {
  const onSubmit = vi.fn<DownloadFormProps['onSubmit']>().mockResolvedValue({ failures: [] });
  const view = render(<DownloadForm onSubmit={onSubmit} settings={settings} {...props} />);
  return { onSubmit: (props.onSubmit as typeof onSubmit) ?? onSubmit, ...view };
}

async function openAdvanced(link = 'https://e.com/a.zip') {
  fireEvent.change(smallBox(), { target: { value: link } });
  fireEvent.click(screen.getByTitle('Toggle download options'));
  fireEvent.click(screen.getByRole('button', { name: 'Show advanced options' }));
  return screen.findByLabelText('Proxy mode', {}, { timeout: 5000 });
}

beforeEach(() => {
  vi.clearAllMocks();
  vi.mocked(api.getCategories).mockResolvedValue([{ id: 'cat-1', name: 'Media', directory: 'C:\\Media' }]);
  vi.mocked(api.resolveCapabilities).mockResolvedValue(caps());
});

describe('several links', () => {
  it('keeps the refused ones of 120 pasted links, each with its reason, also when a link is there twice', async () => {
    const links = Array.from({ length: 120 }, (_, i) => `https://e.com/${i}.zip`);
    links[7] = 'sftp://e.com/7';
    links[60] = links[59]; // the second one is refused, the first one is not
    links[119] = 'https://me:s3cret@e.com/private';
    const onSubmit = vi.fn<DownloadFormProps['onSubmit']>().mockResolvedValue({
      failures: [
        { index: 119, source: links[119], message: 'The link contains a password.' },
        { index: 7, source: links[7], message: 'Only web links work.' },
        { index: 60, source: links[60], message: 'Already in the list.' },
      ],
    });
    const { container } = renderForm({ onSubmit });

    paste(smallBox(), links.join('\r\n'));
    expect(largeBox()).toHaveValue(links.join('\n'));
    start();

    const alert = await screen.findByRole('alert');
    expect(onSubmit).toHaveBeenCalledTimes(1);
    expect(onSubmit.mock.calls[0][0]).toEqual(links);
    expect(largeBox()).toHaveValue([links[7], links[60], links[119]].join('\n'));
    expect(alert).toHaveTextContent('117 added, 3 not added. The links below are still here.');
    const reason = (text: string) => within(alert).getByText(text).closest('li')!;
    expect(reason('Only web links work.')).toHaveTextContent('sftp://e.com/7');
    expect(reason('Already in the list.')).toHaveTextContent('https://e.com/59.zip');
    expect(reason('The link contains a password.')).toHaveTextContent('https://e.com/private');
    // The password stands in the box only, where the user typed it.
    expect(container.innerHTML.replace(/<textarea[\s\S]*?<\/textarea>/, '')).not.toContain('s3cret');

    // A link that the user removes is not listed any more.
    fireEvent.change(largeBox(), { target: { value: links[7] } });
    expect(within(screen.getByRole('alert')).queryByText('Already in the list.')).not.toBeInTheDocument();
    fireEvent.change(largeBox(), { target: { value: '' } });
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  });

  it('writes the same reason once and offers the next step', async () => {
    const message = 'yt-dlp is unavailable. Install yt-dlp in Settings and restart GoDownloader to enable media downloads.';
    const onOpenSettings = vi.fn();
    const links = ['https://youtu.be/a', 'https://youtu.be/b'];
    renderForm({
      onOpenSettings,
      onSubmit: vi.fn().mockResolvedValue({ failures: links.map((source, index) => ({ index, source, message })) }),
    });
    paste(smallBox(), links.join('\n'));
    start();
    expect(await screen.findAllByText(message)).toHaveLength(1);
    fireEvent.click(screen.getByRole('button', { name: 'Install in Settings' }));
    expect(onOpenSettings).toHaveBeenCalledWith('dependencies');
  });

  it('puts pasted lines between the text around the cursor and moves the cursor along', () => {
    renderForm();
    const box = smallBox() as HTMLInputElement;
    fireEvent.change(box, { target: { value: 'https://e.com/first https://e.com/last' } });
    box.setSelectionRange(19, 19);
    paste(box, '\nhttps://e.com/2\n\nhttps://e.com/3\n');
    const large = largeBox() as HTMLTextAreaElement;
    expect(large).toHaveValue('https://e.com/first\nhttps://e.com/2\nhttps://e.com/3\nhttps://e.com/last');
    expect(large).toHaveFocus();
    expect(large.value.slice(0, large.selectionStart)).toMatch(/\/3$/);
  });

  it('leaves a single pasted link to the browser', () => {
    renderForm();
    expect(paste(smallBox(), 'https://e.com/1\r\n')).toBe(true); // not prevented
    expect(smallBox()).toBeInTheDocument();
  });

  it('starts only the shown link in the small box and keeps the others', async () => {
    const { onSubmit } = renderForm();
    paste(smallBox(), 'https://e.com/1\nhttps://e.com/2');
    fireEvent.click(screen.getByTitle('Toggle download options'));
    fireEvent.click(screen.getByRole('button', { name: /Single URL/ }));
    start();
    await waitFor(() => expect(smallBox()).toHaveValue('https://e.com/2'));
    expect(onSubmit.mock.calls[0][0]).toEqual(['https://e.com/1']);
  });

  it('shows the reason for a single refused link and keeps the link', async () => {
    const onSubmit = vi.fn().mockResolvedValue({ failures: [{ index: 0, source: 'x', message: 'The link is not valid.' }] });
    renderForm({ onSubmit });
    fireEvent.change(smallBox(), { target: { value: 'x' } });
    start();
    expect((await screen.findByRole('alert')).textContent).toBe('The link is not valid.');
    expect(smallBox()).toHaveValue('x');
  });

  it('chooses the next step by the code of a rejected request', async () => {
    const onOpenSettings = vi.fn();
    const error = Object.assign(new Error('Something is missing.'), { code: 'YT_DLP_UNAVAILABLE' });
    renderForm({ onOpenSettings, onSubmit: vi.fn().mockRejectedValue(error) });
    fireEvent.change(smallBox(), { target: { value: 'https://youtu.be/a' } });
    start();
    fireEvent.click(await screen.findByRole('button', { name: 'Install in Settings' }));
    expect(onOpenSettings).toHaveBeenCalledWith('dependencies');
  });
});

describe('start is blocked with a reason', () => {
  it('until a category is chosen, also for one that was removed in the settings', async () => {
    const { onSubmit, rerender } = renderForm({ categoriesVersion: 1 });
    fireEvent.change(smallBox(), { target: { value: 'https://e.com/a' } });
    fireEvent.click(screen.getByTitle('Toggle download options'));
    fireEvent.click(screen.getByRole('button', { name: 'Category' }));
    await screen.findByRole('option', { name: /Media/ });
    fireEvent.change(screen.getByLabelText('Select category'), { target: { value: 'cat-1' } });

    vi.mocked(api.getCategories).mockResolvedValue([{ id: 'cat-2', name: 'Other', directory: 'C:\\O' }]);
    rerender(<DownloadForm onSubmit={onSubmit} settings={settings} categoriesVersion={2} />);
    await screen.findByRole('option', { name: /Other/ });
    // Closed options are opened again: the message is about something in there.
    fireEvent.click(screen.getByTitle('Toggle download options'));
    start();
    expect(screen.getByRole('alert')).toHaveTextContent('Choose a category or select Default folder.');
    expect(onSubmit).not.toHaveBeenCalled();

    fireEvent.change(screen.getByLabelText('Select category'), { target: { value: 'cat-2' } });
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    start();
    await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(1));
    expect(onSubmit.mock.calls[0][2]).toBe('cat-2');
  });

  it('until a folder is entered, for links and for torrent files', async () => {
    const onUploadTorrent = vi.fn().mockResolvedValue(undefined);
    const { container, onSubmit } = renderForm({ onUploadTorrent });
    fireEvent.change(smallBox(), { target: { value: 'https://e.com/a' } });
    fireEvent.click(screen.getByTitle('Toggle download options'));
    fireEvent.click(screen.getByRole('button', { name: 'Custom folder' }));
    start();
    expect(screen.getByRole('alert')).toHaveTextContent('Enter a folder or select Default folder.');
    fireEvent.change(container.querySelector('input[type="file"]')!, { target: { files: [new File(['d'], 'x.torrent')] } });
    expect(screen.getByRole('alert')).toHaveTextContent('Enter a folder or select Default folder.');
    expect(onSubmit).not.toHaveBeenCalled();
    expect(onUploadTorrent).not.toHaveBeenCalled();
  });

  it('while a header line has no colon, but not when the links cannot use headers', async () => {
    const { onSubmit } = renderForm();
    await openAdvanced();
    const headers = screen.getByLabelText(/Custom HTTP Headers/);
    fireEvent.change(headers, { target: { value: 'X-One: 1\nBearer abc' } });
    start();
    expect(await screen.findByRole('alert')).toHaveTextContent(
      'Header line 2 needs a name and a colon, for example Referer: https://example.com',
    );
    expect(onSubmit).not.toHaveBeenCalled();

    vi.mocked(api.resolveCapabilities).mockResolvedValue(caps([], ['customHeaders', 'proxy']));
    fireEvent.change(smallBox(), { target: { value: 'magnet:?xt=urn:btih:abc' } });
    await waitFor(() => expect(screen.queryByRole('alert')).not.toBeInTheDocument(), { timeout: 5000 });
    expect(screen.getByText('Not used for this link: HTTP headers.')).toBeInTheDocument();
    start();
    await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(1));
    expect(onSubmit.mock.calls[0][5]).toBeUndefined();
  });

  it.each([
    ['proxy', 'proxy', 'Proxy mode', 'disabled'],
    ['customHeaders', 'HTTP headers', /Custom HTTP Headers/, 'Referer: https://e.com'],
    ['userAgent', 'User-Agent', 'User-Agent string', 'x'],
    ['retryPolicy', 'retry settings', 'Retry wait (seconds)', '1'],
    ['timeoutPolicy', 'timeouts', 'Request timeout (sec)', '90'],
    ['connections', 'connection settings', 'Max per server', '3'],
    ['downloadLimit', 'download limit', 'Download limit (MiB/s)', '1'],
    ['uploadLimit', 'upload limit', 'Upload limit (MiB/s)', '1'],
  ] as const)('while one of several links cannot use what was entered: %s', async (capability, name, label, value) => {
    const { onSubmit } = renderForm();
    await openAdvanced();
    fireEvent.change(screen.getByLabelText(label), { target: { value } });
    fireEvent.click(screen.getByTitle('Toggle download options')); // closed: nothing of it is visible

    vi.mocked(api.resolveCapabilities).mockResolvedValue(caps([], [capability]));
    paste(smallBox(), '\nmagnet:?xt=urn:btih:abc\nhttps://e.com/b.zip');
    start();
    expect(await screen.findByRole('alert', {}, { timeout: 5000 })).toHaveTextContent(
      `Not all of these links can use these options: ${name}. Add web, video and torrent links separately, or clear the options.`,
    );
    expect(onSubmit).not.toHaveBeenCalled();

    // The option can be cleared, although not every link supports it.
    fireEvent.change(screen.getByLabelText(label), { target: { value: '' } });
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    start();
    await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(1));
    expect(onSubmit.mock.calls[0][5]).toBeUndefined();
  });

  it('while the chosen proxy cannot be used for the only link', async () => {
    const { onSubmit } = renderForm();
    fireEvent.change(await openAdvanced(), { target: { value: 'custom' } });
    fireEvent.change(screen.getByLabelText('Proxy host'), { target: { value: '127.0.0.1' } });
    fireEvent.change(screen.getByLabelText('Proxy port'), { target: { value: '9050' } });
    vi.mocked(api.resolveCapabilities).mockResolvedValue(caps([], ['proxy']));
    fireEvent.change(smallBox(), { target: { value: 'magnet:?xt=urn:btih:abc' } });
    start();
    expect(await screen.findByText(/The chosen proxy cannot be used for this link/, {}, { timeout: 5000 })).toBeInTheDocument();
    expect(onSubmit).not.toHaveBeenCalled();
    fireEvent.change(screen.getByLabelText('Proxy mode'), { target: { value: '' } });
    start();
    await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(1));
  });

  it('while a custom proxy has no address or a type that the links cannot use', async () => {
    const { onSubmit } = renderForm();
    fireEvent.change(await openAdvanced(), { target: { value: 'custom' } });
    fireEvent.change(screen.getByLabelText('Proxy protocol'), { target: { value: 'socks5' } });
    start();
    expect(await screen.findByRole('alert')).toHaveTextContent('Enter the host and the port of the proxy');
    fireEvent.change(screen.getByLabelText('Proxy host'), { target: { value: ' 127.0.0.1 ' } });
    fireEvent.change(screen.getByLabelText('Proxy port'), { target: { value: '1080' } });
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();

    vi.mocked(api.resolveCapabilities).mockResolvedValue(caps(['http']));
    fireEvent.change(smallBox(), { target: { value: 'https://e.com/b' } });
    start(); // at once: the options are checked for the new link, not for the old one
    expect(await screen.findByText(/SOCKS5 proxies do not work for these links/, {}, { timeout: 5000 })).toBeInTheDocument();
    expect(onSubmit).not.toHaveBeenCalled();
    const protocol = screen.getByLabelText('Proxy protocol');
    expect(within(protocol).getAllByRole('option').map((o) => o.textContent)).toEqual(['Choose a protocol…', 'HTTP']);

    fireEvent.change(protocol, { target: { value: 'http' } });
    start();
    await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(1));
    expect(onSubmit.mock.calls[0][5]?.proxy).toEqual({ mode: 'custom', protocol: 'http', host: '127.0.0.1', port: 1080 });
  });
});

describe('only what the user chose is sent', () => {
  it('sends neither conflict policy nor network options when nothing was changed or a change was taken back', async () => {
    const { onSubmit } = renderForm();
    const proxy = await openAdvanced();
    expect(within(proxy).getByRole('option', { selected: true })).toHaveTextContent('Use default from Settings (Custom proxy)');
    const conflict = screen.getByLabelText('Filename collision');
    expect(within(conflict).getByRole('option', { selected: true })).toHaveTextContent(
      'Use default from Settings (Overwrite existing)',
    );

    for (const [element, value] of [
      [conflict, 'fail'],
      [proxy, 'custom'],
      [screen.getByLabelText('Max attempts'), '3'],
      [screen.getByLabelText('User-Agent string'), 'x'],
    ] as const) {
      fireEvent.change(element, { target: { value } });
    }
    fireEvent.change(screen.getByLabelText('Proxy password'), { target: { value: 'secret' } });
    for (const element of [conflict, proxy, screen.getByLabelText('Max attempts'), screen.getByLabelText('User-Agent string')]) {
      fireEvent.change(element, { target: { value: '' } });
    }
    start();
    await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(1));
    expect(onSubmit.mock.calls[0]).toEqual([['https://e.com/a.zip'], 'normal', ...Array(8).fill(undefined)]);
  });

  it('sends the chosen conflict policy and "No proxy"', async () => {
    const { onSubmit } = renderForm();
    fireEvent.change(await openAdvanced(), { target: { value: 'disabled' } });
    fireEvent.change(screen.getByLabelText('Filename collision'), { target: { value: 'rename' } });
    start();
    await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(1));
    expect(onSubmit.mock.calls[0][4]).toBe('rename');
    expect(onSubmit.mock.calls[0][5]).toEqual({ proxy: { mode: 'disabled' } });
  });

  it('fills a half-filled group from the settings', async () => {
    const { onSubmit } = renderForm();
    await openAdvanced();
    expect(screen.getByLabelText('Connections (split)')).toHaveAttribute('placeholder', '8');
    fireEvent.change(screen.getByLabelText('Max per server'), { target: { value: '3' } });
    fireEvent.change(screen.getByLabelText('Retry wait (seconds)'), { target: { value: '1' } });
    fireEvent.change(screen.getByLabelText('Request timeout (sec)'), { target: { value: '90' } });
    start();
    await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(1));
    expect(onSubmit.mock.calls[0][5]).toEqual({
      directConnections: { split: 8, maxConnectionsPerServer: 3, minSplitSizeBytes: 1_572_865 },
      retryPolicy: { maxAttempts: 7, retryWaitSeconds: 1 },
      timeoutPolicy: { connectTimeoutSeconds: 21, requestTimeoutSeconds: 90 },
    });
  });

  it('says when the options could not be loaded', async () => {
    vi.mocked(api.resolveCapabilities).mockRejectedValue(new Error('No answer.'));
    renderForm();
    fireEvent.change(smallBox(), { target: { value: 'https://e.com/a.zip' } });
    fireEvent.click(screen.getByTitle('Toggle download options'));
    fireEvent.click(screen.getByRole('button', { name: 'Show advanced options' }));
    expect(await screen.findByText('The options could not be loaded.', {}, { timeout: 5000 })).toBeInTheDocument();
  });

  it('asks for the options of all links together', async () => {
    renderForm();
    paste(smallBox(), 'https://e.com/1\nmagnet:?xt=urn:btih:abc');
    await waitFor(
      () => expect(api.resolveCapabilities).toHaveBeenCalledWith(['https://e.com/1', 'magnet:?xt=urn:btih:abc'], undefined),
      { timeout: 5000 },
    );
  });

  it('sends a torrent file only with the options that torrents have', async () => {
    const onUploadTorrent = vi.fn().mockResolvedValue(undefined);
    const { container } = renderForm({ onUploadTorrent });
    fireEvent.change(await openAdvanced(), { target: { value: 'disabled' } });
    fireEvent.change(screen.getByLabelText('User-Agent string'), { target: { value: 'x' } });
    fireEvent.change(screen.getByLabelText('Download limit (MiB/s)'), { target: { value: '0.25' } });
    fireEvent.change(container.querySelector('input[type="file"]')!, { target: { files: [new File(['d'], 'x.torrent')] } });
    await waitFor(() => expect(onUploadTorrent).toHaveBeenCalledTimes(1));
    expect(onUploadTorrent.mock.calls[0][4]).toEqual({ downloadLimitBytesPerSecond: MIB / 4 });
  });

  it('does not start a torrent file without the chosen proxy before the user knows', async () => {
    const onUploadTorrent = vi.fn().mockResolvedValue(undefined);
    const { container } = renderForm({ onUploadTorrent });
    fireEvent.change(await openAdvanced(), { target: { value: 'system' } });
    const add = () =>
      fireEvent.change(container.querySelector('input[type="file"]')!, { target: { files: [new File(['d'], 'x.torrent')] } });
    add();
    expect(await screen.findByRole('alert')).toHaveTextContent('Torrents use the proxy that is set in qBittorrent');
    expect(onUploadTorrent).not.toHaveBeenCalled();
    expect(screen.getByLabelText('Proxy mode')).toHaveValue('');
    add();
    await waitFor(() => expect(onUploadTorrent).toHaveBeenCalledTimes(1));
  });

  it('sends the chosen proxy with a torrent file for the built-in engine', async () => {
    const onUploadTorrent = vi.fn().mockResolvedValue(undefined);
    const { container } = renderForm({ onUploadTorrent, settings: { torrentEngineAutomatic: 'torrent' } });
    fireEvent.change(await openAdvanced(), { target: { value: 'custom' } });
    fireEvent.change(screen.getByLabelText('User-Agent string'), { target: { value: 'x' } });
    const add = () =>
      fireEvent.change(container.querySelector('input[type="file"]')!, { target: { files: [new File(['d'], 'x.torrent')] } });
    add();
    expect(await screen.findByRole('alert')).toHaveTextContent('Enter the host and the port of the proxy');
    expect(onUploadTorrent).not.toHaveBeenCalled();
    fireEvent.change(screen.getByLabelText('Proxy host'), { target: { value: 'proxy.lan' } });
    fireEvent.change(screen.getByLabelText('Proxy port'), { target: { value: '1080' } });
    add();
    await waitFor(() => expect(onUploadTorrent).toHaveBeenCalledTimes(1));
    expect(onUploadTorrent.mock.calls[0][4]).toEqual({ proxy: { mode: 'custom', protocol: 'http', host: 'proxy.lan', port: 1080 } });
  });
});

describe('folder and torrent file dialogs', () => {
  it('fills in the chosen folder, keeps the old one after Cancel and shows an error', async () => {
    const onPickFolder = vi.fn().mockResolvedValueOnce('D:\\Films').mockResolvedValueOnce(null).mockRejectedValueOnce(new Error('No dialog.'));
    renderForm({ onPickFolder });
    fireEvent.click(screen.getByTitle('Toggle download options'));
    fireEvent.click(screen.getByRole('button', { name: 'Custom folder' }));
    const folder = screen.getByLabelText('Custom destination path');
    const browse = screen.getByRole('button', { name: 'Browse…' });
    fireEvent.click(browse);
    await waitFor(() => expect(folder).toHaveValue('D:\\Films'));
    fireEvent.click(browse);
    await waitFor(() => expect(onPickFolder).toHaveBeenLastCalledWith('D:\\Films'));
    fireEvent.click(browse);
    expect(await screen.findByRole('alert')).toHaveTextContent('No dialog.');
    expect(folder).toHaveValue('D:\\Films');
  });

  it('has no Browse button in the browser version', () => {
    renderForm();
    fireEvent.click(screen.getByTitle('Toggle download options'));
    fireEvent.click(screen.getByRole('button', { name: 'Custom folder' }));
    expect(screen.queryByRole('button', { name: 'Browse…' })).not.toBeInTheDocument();
  });

  it('accepts the same torrent file again after a failure', async () => {
    const onUploadTorrent = vi.fn().mockRejectedValue(new Error('No answer.'));
    const { container } = renderForm({ onUploadTorrent });
    const input = container.querySelector<HTMLInputElement>('input[type="file"]')!;
    const user = userEvent.setup();
    const file = new File(['d'], 'x.torrent');
    await user.upload(input, file);
    await screen.findByRole('alert');
    expect(input.value).toBe(''); // the browser reports the same file only when it was reset
    await user.upload(input, file);
    await waitFor(() => expect(onUploadTorrent).toHaveBeenCalledTimes(2));
  });
});
