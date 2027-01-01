import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { JobCapabilities } from '../../types';
import * as api from '../../api';
import { AdvancedDownloadOptions } from './AdvancedDownloadOptions';
import { BasicDownloadOptions } from './BasicDownloadOptions';
import { DestinationSelector } from './DestinationSelector';
import { DownloadForm } from './DownloadForm';
import { buildNetworkPolicy, parseHeaders, parseTrackers, resolveDestination } from './downloadPolicy';

vi.mock('../../api', async () => {
  const actual = await vi.importActual<typeof import('../../api')>('../../api');
  return {
    ...actual,
    getCategories: vi.fn(),
    resolveCapabilities: vi.fn(),
  };
});

const cap = (supported: boolean) => ({ supported, mutableNow: supported });

function caps(overrides: Partial<Record<Exclude<keyof JobCapabilities, 'directLinks'>, boolean>> = {}): JobCapabilities {
  const keys: Array<Exclude<keyof JobCapabilities, 'directLinks'>> = [
    'pause', 'resume', 'cancel', 'retry', 'downloadLimit', 'uploadLimit', 'proxy', 'userAgent',
    'customHeaders', 'retryPolicy', 'timeoutPolicy', 'connections', 'fileSelection', 'trackers', 'seedingPolicy',
  ];
  const out = {} as JobCapabilities;
  for (const k of keys) out[k] = cap(overrides[k] ?? true);
  return out;
}

type AdvProps = Parameters<typeof AdvancedDownloadOptions>[0];

function advancedProps(overrides: Partial<AdvProps> = {}): AdvProps {
  return {
    capabilities: caps(),
    loading: false,
    downloadLimitMiB: '1',
    onDownloadLimitChange: vi.fn(),
    uploadLimitMiB: '2',
    onUploadLimitChange: vi.fn(),
    proxyMode: 'custom',
    onProxyModeChange: vi.fn(),
    proxyProtocol: 'http',
    onProxyProtocolChange: vi.fn(),
    proxyHost: 'h',
    onProxyHostChange: vi.fn(),
    proxyPort: '1',
    onProxyPortChange: vi.fn(),
    proxyUsername: 'u',
    onProxyUsernameChange: vi.fn(),
    proxyPassword: 'p',
    onProxyPasswordChange: vi.fn(),
    userAgent: 'ua',
    onUserAgentChange: vi.fn(),
    headersRaw: 'A: b',
    onHeadersRawChange: vi.fn(),
    maxAttempts: '3',
    onMaxAttemptsChange: vi.fn(),
    retryWaitSeconds: '5',
    onRetryWaitSecondsChange: vi.fn(),
    connectTimeoutSeconds: '30',
    onConnectTimeoutSecondsChange: vi.fn(),
    requestTimeoutSeconds: '60',
    onRequestTimeoutSecondsChange: vi.fn(),
    split: '5',
    onSplitChange: vi.fn(),
    maxConnectionsPerServer: '1',
    onMaxConnectionsPerServerChange: vi.fn(),
    minSplitMiB: '20',
    onMinSplitMiBChange: vi.fn(),
    trackersRaw: '',
    onTrackersRawChange: vi.fn(),
    ...overrides,
  };
}

describe('AdvancedDownloadOptions', () => {
  it('shows a loading indicator while capabilities resolve', () => {
    render(<AdvancedDownloadOptions {...advancedProps({ loading: true })} />);
    expect(screen.getByText('Checking which options these links support…')).toBeInTheDocument();
    expect(screen.queryByText('Bandwidth Limits')).not.toBeInTheDocument();
  });

  it('asks for a source when no capabilities are known', () => {
    render(<AdvancedDownloadOptions {...advancedProps({ capabilities: null })} />);
    expect(screen.getByText(/Enter a link to see its options/)).toBeInTheDocument();
  });

  it('routes every field change to its own callback', () => {
    const props = advancedProps();
    render(<AdvancedDownloadOptions {...props} />);

    const cases: Array<[string, string, keyof AdvProps]> = [
      ['download-limit-input', '7', 'onDownloadLimitChange'],
      ['upload-limit-input', '8', 'onUploadLimitChange'],
      ['proxy-mode-select', 'system', 'onProxyModeChange'],
      ['proxy-protocol-select', 'socks5', 'onProxyProtocolChange'],
      ['proxy-host-input', 'proxy.local', 'onProxyHostChange'],
      ['proxy-port-input', '3128', 'onProxyPortChange'],
      ['proxy-username-input', 'alice', 'onProxyUsernameChange'],
      ['proxy-password-input', 'secret', 'onProxyPasswordChange'],
      ['user-agent-input', 'Bot/1', 'onUserAgentChange'],
      ['custom-headers-textarea', 'X-A: 1', 'onHeadersRawChange'],
      ['max-attempts-input', '9', 'onMaxAttemptsChange'],
      ['retry-wait-input', '11', 'onRetryWaitSecondsChange'],
      ['connect-timeout-input', '12', 'onConnectTimeoutSecondsChange'],
      ['request-timeout-input', '13', 'onRequestTimeoutSecondsChange'],
      ['split-connections-input', '4', 'onSplitChange'],
      ['max-per-server-input', '2', 'onMaxConnectionsPerServerChange'],
      ['min-split-input', '10', 'onMinSplitMiBChange'],
      ['trackers-textarea', 'udp://t/announce', 'onTrackersRawChange'],
    ];
    for (const [id, value, cb] of cases) {
      const el = document.getElementById(id);
      expect(el, id).not.toBeNull();
      fireEvent.change(el!, { target: { value } });
      expect(props[cb], cb).toHaveBeenCalledWith(value);
    }
  });

  it('hides sections whose capabilities are unsupported and custom proxy fields unless custom', () => {
    render(
      <AdvancedDownloadOptions
        {...advancedProps({
          proxyMode: 'system',
          capabilities: caps({
            downloadLimit: false,
            uploadLimit: false,
            userAgent: false,
            customHeaders: false,
            retryPolicy: false,
            timeoutPolicy: false,
            connections: false,
            trackers: false,
          }),
        })}
      />,
    );
    expect(screen.queryByText('Bandwidth Limits')).not.toBeInTheDocument();
    expect(screen.getByText('Proxy & Headers')).toBeInTheDocument();
    expect(screen.getByLabelText('Proxy mode')).toHaveValue('system');
    expect(screen.queryByLabelText('Proxy host')).not.toBeInTheDocument();
    expect(screen.queryByLabelText('User-Agent string')).not.toBeInTheDocument();
    expect(screen.queryByText('Retry & Timeout Policy')).not.toBeInTheDocument();
    expect(screen.queryByText('Direct Download Tuning')).not.toBeInTheDocument();
    expect(screen.queryByText('Custom Trackers')).not.toBeInTheDocument();
  });

  it('shows only the supported half of paired sections and honours disabled', () => {
    render(
      <AdvancedDownloadOptions
        {...advancedProps({
          disabled: true,
          capabilities: caps({ downloadLimit: false, retryPolicy: false, proxy: false, userAgent: false }),
        })}
      />,
    );
    expect(screen.queryByLabelText('Download limit (MiB/s)')).not.toBeInTheDocument();
    expect(screen.getByLabelText('Upload limit (MiB/s)')).toBeDisabled();
    expect(screen.queryByLabelText('Proxy mode')).not.toBeInTheDocument();
    expect(screen.getByLabelText(/Custom HTTP Headers/)).toBeDisabled();
    expect(screen.queryByLabelText('Max attempts')).not.toBeInTheDocument();
    expect(screen.getByLabelText('Connect timeout (sec)')).toHaveValue(30);
  });

  it('renders nothing but the wrapper when every capability is unsupported', () => {
    const none = caps(Object.fromEntries(Object.keys(caps()).map((k) => [k, false])));
    const { container } = render(<AdvancedDownloadOptions {...advancedProps({ capabilities: none })} />);
    expect(container.querySelectorAll('h4')).toHaveLength(0);
  });
});

describe('BasicDownloadOptions and DestinationSelector', () => {
  const categories = [
    { id: 'c1', name: 'Video', directory: 'D:\\Video' },
    { id: 'c2', name: 'Docs', directory: 'D:\\Docs' },
  ];

  it('forwards priority and conflict policy changes', () => {
    const onPriorityChange = vi.fn();
    const onConflictPolicyChange = vi.fn();
    render(
      <BasicDownloadOptions
        priority="normal"
        onPriorityChange={onPriorityChange}
        destinationMode="default"
        onDestinationModeChange={vi.fn()}
        categories={categories}
        selectedCategoryId=""
        onCategoryChange={vi.fn()}
        customDestDir=""
        onCustomDestDirChange={vi.fn()}
        conflictPolicy="rename"
        onConflictPolicyChange={onConflictPolicyChange}
      />,
    );
    fireEvent.change(screen.getByLabelText('Priority'), { target: { value: 'low' } });
    expect(onPriorityChange).toHaveBeenCalledWith('low');
    fireEvent.change(screen.getByLabelText('Filename collision'), { target: { value: 'fail' } });
    expect(onConflictPolicyChange).toHaveBeenCalledWith('fail');
    expect(screen.getByRole('button', { name: 'Default folder' })).toHaveAttribute('aria-pressed', 'true');
  });

  it.each(['default', 'category', 'custom'] as const)('selects destination mode %s', (target) => {
    const onModeChange = vi.fn();
    render(
      <DestinationSelector
        mode="default"
        onModeChange={onModeChange}
        categories={categories}
        selectedCategoryId=""
        onCategoryChange={vi.fn()}
        customDestDir=""
        onCustomDestDirChange={vi.fn()}
      />,
    );
    const label = { default: 'Default folder', category: 'Category', custom: 'Custom folder' }[target];
    fireEvent.click(screen.getByRole('button', { name: label }));
    expect(onModeChange).toHaveBeenCalledWith(target);
  });

  it('lists categories in category mode and reports the chosen one', () => {
    const onCategoryChange = vi.fn();
    render(
      <DestinationSelector
        mode="category"
        onModeChange={vi.fn()}
        categories={categories}
        selectedCategoryId="c2"
        onCategoryChange={onCategoryChange}
        customDestDir=""
        onCustomDestDirChange={vi.fn()}
      />,
    );
    const select = screen.getByLabelText('Select category');
    expect(select).toHaveValue('c2');
    expect(screen.getByRole('option', { name: 'Video (D:\\Video)' })).toBeInTheDocument();
    fireEvent.change(select, { target: { value: 'c1' } });
    expect(onCategoryChange).toHaveBeenCalledWith('c1');
    expect(screen.queryByLabelText('Custom destination path')).not.toBeInTheDocument();
  });

  it('edits the custom folder path in custom mode and disables everything when disabled', () => {
    const onCustomDestDirChange = vi.fn();
    render(
      <DestinationSelector
        mode="custom"
        onModeChange={vi.fn()}
        categories={categories}
        selectedCategoryId=""
        onCategoryChange={vi.fn()}
        customDestDir={'E:\\Out'}
        onCustomDestDirChange={onCustomDestDirChange}
        disabled
      />,
    );
    const input = screen.getByLabelText('Custom destination path');
    expect(input).toHaveValue('E:\\Out');
    expect(input).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Custom folder' })).toHaveAttribute('aria-pressed', 'true');
    expect(screen.getByRole('button', { name: 'Category' })).toBeDisabled();
    fireEvent.change(input, { target: { value: 'F:\\New' } });
    expect(onCustomDestDirChange).toHaveBeenCalledWith('F:\\New');
  });
});

describe('downloadPolicy edge cases', () => {
  it('ignores blank custom paths and empty category ids', () => {
    expect(resolveDestination('custom', undefined, '   ')).toEqual({});
    expect(resolveDestination('category', '', 'x')).toEqual({});
    expect(resolveDestination('custom', undefined, '  C:\\x  ')).toEqual({ destinationDir: 'C:\\x' });
  });

  it('skips malformed header lines and returns undefined when none are valid', () => {
    expect(parseHeaders('no-colon\n: empty-name\n  ')).toBeUndefined();
    expect(parseHeaders('Bad\nX-Ok:  v:w ')).toEqual([{ name: 'X-Ok', value: 'v:w' }]);
  });

  it('returns undefined trackers for whitespace-only lines', () => {
    expect(parseTrackers('  \n ')).toBeUndefined();
    expect(parseTrackers(' a \n\n b ')).toEqual(['a', 'b']);
  });

  it('drops negative or non-numeric rate limits', () => {
    expect(buildNetworkPolicy({ downloadLimitMiB: '-1', uploadLimitMiB: 'abc' })).toBeUndefined();
    expect(buildNetworkPolicy({ uploadLimitMiB: '0.5' })).toEqual({ uploadLimitBytesPerSecond: 524288 });
  });

  it('builds system proxy and custom proxy defaults', () => {
    expect(buildNetworkPolicy({ proxyMode: 'system' })).toEqual({ proxy: { mode: 'system' } });
    expect(buildNetworkPolicy({ proxyMode: 'custom' })).toEqual({
      proxy: { mode: 'custom', protocol: 'http', host: '', port: undefined, username: undefined },
    });
    expect(buildNetworkPolicy({ proxyMode: 'disabled' })).toEqual({ proxy: { mode: 'disabled' } });
    expect(buildNetworkPolicy({ proxyMode: '', proxyHost: 'left over', proxyPassword: 'x' })).toBeUndefined();
  });

  it('fills defaults for partial retry, timeout and connection inputs', () => {
    expect(buildNetworkPolicy({ retryWaitSeconds: '4' })).toEqual({
      retryPolicy: { maxAttempts: 0, retryWaitSeconds: 4 },
    });
    expect(buildNetworkPolicy({ requestTimeoutSeconds: '9' })).toEqual({
      timeoutPolicy: { connectTimeoutSeconds: 0, requestTimeoutSeconds: 9 },
    });
    expect(buildNetworkPolicy({ minSplitMiB: '2' })).toEqual({
      directConnections: { split: 5, maxConnectionsPerServer: 4, minSplitSizeBytes: 2 * 1024 * 1024 },
    });
    expect(buildNetworkPolicy({ maxConnectionsPerServer: '3' })).toEqual({
      directConnections: { split: 5, maxConnectionsPerServer: 3, minSplitSizeBytes: 20 * 1024 * 1024 },
    });
  });

  it('omits every field whose capability is explicitly unsupported', () => {
    const policy = buildNetworkPolicy({
      downloadLimitMiB: '1',
      uploadLimitMiB: '1',
      proxyMode: 'system',
      userAgent: 'ua',
      headersRaw: 'A: b',
      maxAttempts: '2',
      connectTimeoutSeconds: '2',
      split: '2',
      supportedCapabilities: {
        downloadLimit: false,
        uploadLimit: false,
        proxy: false,
        userAgent: false,
        customHeaders: false,
        retryPolicy: false,
        timeoutPolicy: false,
        connections: false,
      },
    });
    expect(policy).toBeUndefined();
  });

  it('ignores whitespace user agents and header text with no valid header', () => {
    expect(buildNetworkPolicy({ userAgent: '   ', headersRaw: 'junk' })).toBeUndefined();
  });
});

describe('DownloadForm options panel', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    vi.mocked(api.getCategories).mockResolvedValue([{ id: 'cat-1', name: 'Media', directory: 'C:\\Media' }]);
    vi.mocked(api.resolveCapabilities).mockResolvedValue(caps({ trackers: true }));
  });

  it('collapses both panels from the chevron and toggles the advanced panel', async () => {
    render(<DownloadForm onSubmit={vi.fn()} />);
    const toggle = screen.getByTitle('Toggle download options');
    fireEvent.click(toggle);
    expect(screen.getByLabelText('Priority')).toBeInTheDocument();
    expect(screen.queryByText(/Enter a link to see its options/)).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Show advanced options' }));
    expect(screen.getByText(/Enter a link to see its options/)).toBeInTheDocument();
    expect(screen.getByRole('button', { name: 'Hide advanced options' })).toHaveAttribute('aria-expanded', 'true');

    fireEvent.click(screen.getByRole('button', { name: 'Hide advanced options' }));
    expect(screen.queryByText(/Enter a link to see its options/)).not.toBeInTheDocument();

    fireEvent.click(screen.getByRole('button', { name: 'Show advanced options' }));
    // Chevron while open collapses basic AND advanced panels.
    fireEvent.click(toggle);
    expect(screen.queryByLabelText('Priority')).not.toBeInTheDocument();
    expect(screen.queryByText(/Enter a link to see its options/)).not.toBeInTheDocument();
  });

  it('switches between single and batch mode without a limit for the number of links', () => {
    render(<DownloadForm onSubmit={vi.fn()} />);
    fireEvent.click(screen.getByTitle('Toggle download options'));
    fireEvent.click(screen.getByTitle('Switch to batch mode'));
    const textarea = screen.getByPlaceholderText(/one per line/);
    const many = Array.from({ length: 101 }, (_, i) => `https://e.com/${i}`).join('\n');
    fireEvent.change(textarea, { target: { value: many } });
    expect(screen.getByText('101 links')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: /Start/ })).not.toBeDisabled();

    fireEvent.click(screen.getByRole('button', { name: /Single URL/ }));
    expect(screen.queryByText('101 links')).not.toBeInTheDocument();
    // The box for one link shows only the first one, and the others are not lost.
    expect(screen.getByPlaceholderText(/Paste a URL or magnet link/)).toHaveValue('https://e.com/0');
    expect(screen.getByRole('button', { name: /Start/ })).not.toBeDisabled();
    fireEvent.click(screen.getByRole('button', { name: 'Show all links' }));
    expect(screen.getByPlaceholderText(/one per line/)).toHaveValue(many);
  });

  it('submits advanced settings, filtered by resolved capabilities, plus trackers', async () => {
    vi.mocked(api.resolveCapabilities).mockResolvedValue(caps({ uploadLimit: false, trackers: true }));
    const onSubmit = vi.fn().mockResolvedValue(undefined);
    render(<DownloadForm onSubmit={onSubmit} />);
    fireEvent.change(screen.getByPlaceholderText(/Paste a URL or magnet link/), {
      target: { value: 'magnet:?xt=urn:btih:abc' },
    });
    fireEvent.click(screen.getByTitle('Toggle download options'));
    fireEvent.click(screen.getByRole('button', { name: 'Show advanced options' }));
    await screen.findByText('Custom Trackers', {}, { timeout: 2000 });

    fireEvent.change(screen.getByLabelText('Download limit (MiB/s)'), { target: { value: '2' } });
    fireEvent.change(screen.getByLabelText('User-Agent string'), { target: { value: ' Agent/2 ' } });
    fireEvent.change(document.getElementById('trackers-textarea')!, {
      target: { value: 'udp://a/announce\n\nudp://b/announce' },
    });
    fireEvent.change(screen.getByLabelText('Priority'), { target: { value: 'high' } });

    fireEvent.click(screen.getByRole('button', { name: /Start/ }));
    await waitFor(() => expect(onSubmit).toHaveBeenCalledTimes(1));
    const [sources, priority, categoryId, destinationDir, conflict, net, seeding, trackers] = onSubmit.mock.calls[0];
    expect(sources).toEqual(['magnet:?xt=urn:btih:abc']);
    expect(priority).toBe('high');
    expect(categoryId).toBeUndefined();
    expect(destinationDir).toBeUndefined();
    expect(conflict).toBeUndefined();
    expect(net).toEqual({ downloadLimitBytesPerSecond: 2 * 1024 * 1024, userAgent: 'Agent/2' });
    expect(seeding).toBeUndefined();
    expect(trackers).toEqual(['udp://a/announce', 'udp://b/announce']);
  });

  it('uses a generic message when submission rejects with a non-Error', async () => {
    const onSubmit = vi.fn().mockRejectedValue('boom');
    render(<DownloadForm onSubmit={onSubmit} />);
    fireEvent.change(screen.getByPlaceholderText(/Paste a URL or magnet link/), {
      target: { value: 'https://e.com/f' },
    });
    fireEvent.click(screen.getByRole('button', { name: /Start/ }));
    expect(await screen.findByRole('alert')).toHaveTextContent('Failed to start download');
  });

  function attachTorrent(container: HTMLElement) {
    const fileInput = container.querySelector('input[type="file"]') as HTMLInputElement;
    const file = new File(['d4:infod'], 'x.torrent', { type: 'application/x-bittorrent' });
    fireEvent.change(fileInput, { target: { files: [file] } });
    return file;
  }

  it('uploads a torrent file with the chosen destination', async () => {
    const onUploadTorrent = vi.fn().mockResolvedValue(undefined);
    const { container } = render(<DownloadForm onSubmit={vi.fn()} onUploadTorrent={onUploadTorrent} />);
    fireEvent.click(screen.getByTitle('Toggle download options'));
    fireEvent.click(screen.getByRole('button', { name: 'Custom folder' }));
    fireEvent.change(screen.getByLabelText('Custom destination path'), { target: { value: ' D:\\T ' } });
    const file = attachTorrent(container);
    await waitFor(() => expect(onUploadTorrent).toHaveBeenCalledTimes(1));
    expect(onUploadTorrent).toHaveBeenCalledWith(file, 'normal', undefined, 'D:\\T', undefined, undefined, undefined);
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  });

  it('reports torrent upload failures, with a generic fallback for non-Errors', async () => {
    const onUploadTorrent = vi.fn().mockRejectedValueOnce('nope').mockRejectedValueOnce(new Error('bad torrent'));
    const { container } = render(<DownloadForm onSubmit={vi.fn()} onUploadTorrent={onUploadTorrent} />);
    attachTorrent(container);
    expect(await screen.findByRole('alert')).toHaveTextContent('Failed to upload torrent');
    attachTorrent(container);
    await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('bad torrent'));
  });

  it('ignores torrent files when no upload handler is provided', () => {
    const onSubmit = vi.fn();
    const { container } = render(<DownloadForm onSubmit={onSubmit} />);
    attachTorrent(container);
    expect(onSubmit).not.toHaveBeenCalled();
    expect(screen.queryByRole('alert')).not.toBeInTheDocument();
  });
});
