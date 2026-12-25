import type {
  AppSettings,
  DirectConnectionPolicy,
  JobCapabilities,
  JobNetworkPolicyOverride,
  HTTPHeaderPolicy,
  ProxyMode,
  ProxyProtocol,
} from '../../types';

export type DestinationMode = 'default' | 'category' | 'custom';

/** '' = the user chose nothing, the settings decide. */
export type ProxyChoice = '' | ProxyMode;

export const PROXY_PROTOCOLS: readonly ProxyProtocol[] = ['http', 'https', 'socks5'];

/** Connection settings used when nothing else is chosen. Same values as networkpolicy.DefaultDirectConnections in Go. */
export const DEFAULT_CONNECTIONS = { split: 5, maxConnectionsPerServer: 4, minSplitMiB: 20 };

export function connectionDefaults(settings?: AppSettings['network']): DirectConnectionPolicy {
  return (
    settings?.directConnections ?? {
      split: DEFAULT_CONNECTIONS.split,
      maxConnectionsPerServer: DEFAULT_CONNECTIONS.maxConnectionsPerServer,
      minSplitSizeBytes: DEFAULT_CONNECTIONS.minSplitMiB * 1024 * 1024,
    }
  );
}

export function resolveDestination(
  mode: DestinationMode,
  categoryId?: string,
  customDestDir?: string,
): { categoryId?: string; destinationDir?: string } {
  if (mode === 'category' && categoryId) {
    return { categoryId };
  }
  if (mode === 'custom' && customDestDir && customDestDir.trim().length > 0) {
    return { destinationDir: customDestDir.trim() };
  }
  return {};
}

/** Why the chosen destination cannot be used yet, or null. */
export function destinationProblem(mode: DestinationMode, categoryId: string, customDestDir: string): string | null {
  if (mode === 'category' && !categoryId) return 'Choose a category or select Default folder.';
  if (mode === 'custom' && !customDestDir.trim()) return 'Enter a folder or select Default folder.';
  return null;
}

/** The proxy types that every entered link can use. */
export function usableProxyProtocols(capabilities: JobCapabilities | null): readonly ProxyProtocol[] {
  const supported = capabilities?.proxy.supportedProtocols;
  return supported?.length ? PROXY_PROTOCOLS.filter((protocol) => supported.includes(protocol)) : PROXY_PROTOCOLS;
}

type OptionCapability = keyof NonNullable<NetworkPolicyInputs['supportedCapabilities']>;

const NETWORK_OPTIONS: readonly {
  capability: OptionCapability;
  label: string;
  fields: readonly Exclude<keyof NetworkPolicyInputs, 'supportedCapabilities'>[];
}[] = [
  { capability: 'proxy', label: 'proxy', fields: ['proxyMode'] },
  { capability: 'customHeaders', label: 'HTTP headers', fields: ['headersRaw'] },
  { capability: 'userAgent', label: 'User-Agent', fields: ['userAgent'] },
  { capability: 'retryPolicy', label: 'retry settings', fields: ['maxAttempts', 'retryWaitSeconds'] },
  { capability: 'timeoutPolicy', label: 'timeouts', fields: ['connectTimeoutSeconds', 'requestTimeoutSeconds'] },
  { capability: 'connections', label: 'connection settings', fields: ['split', 'maxConnectionsPerServer', 'minSplitMiB'] },
  { capability: 'downloadLimit', label: 'download limit', fields: ['downloadLimitMiB'] },
  { capability: 'uploadLimit', label: 'upload limit', fields: ['uploadLimitMiB'] },
];

export type NetworkOption = (typeof NETWORK_OPTIONS)[number];

/** The options that the user filled in although not every entered link can use them. */
export function unusableOptions(inputs: NetworkPolicyInputs, capabilities: JobCapabilities | null): NetworkOption[] {
  return NETWORK_OPTIONS.filter(
    ({ capability, fields }) =>
      capabilities?.[capability].supported === false && fields.some((field) => inputs[field]?.trim()),
  );
}

export const optionNames = (options: readonly NetworkOption[]) => options.map(({ label }) => label).join(', ');

const HEADER_LINE = /^\s*[!#$%&'*+\-.^_`|~0-9a-z]+\s*:/i;

/**
 * Why the entered network options cannot be sent yet, or null. A single link starts without an option that means
 * nothing to it. Without the proxy the server would see another address, so that choice is never left out.
 */
export function networkProblem(
  inputs: NetworkPolicyInputs,
  capabilities: JobCapabilities | null,
  linkCount: number,
): string | null {
  const unusable = unusableOptions(inputs, capabilities);
  if (linkCount > 1 && unusable.length > 0) {
    return `Not all of these links can use these options: ${optionNames(unusable)}. Add web, video and torrent links separately, or clear the options.`;
  }
  if (unusable.some(({ capability }) => capability === 'proxy')) {
    return 'The chosen proxy cannot be used for this link. Set the proxy mode to “Use default from Settings” to start it.';
  }
  if (capabilities?.customHeaders.supported !== false) {
    const wrong = (inputs.headersRaw ?? '').split('\n').findIndex((line) => line.trim() !== '' && !HEADER_LINE.test(line));
    if (wrong !== -1) {
      return `Header line ${wrong + 1} needs a name and a colon, for example Referer: https://example.com`;
    }
  }
  if (inputs.proxyMode === 'custom') {
    if (!inputs.proxyHost?.trim() || !inputs.proxyPort) {
      return 'Enter the host and the port of the proxy, or choose another proxy mode.';
    }
    const protocol = inputs.proxyProtocol || 'http';
    if (!usableProxyProtocols(capabilities).includes(protocol)) {
      return `${protocol.toUpperCase()} proxies do not work for these links. Choose another proxy protocol.`;
    }
  }
  return null;
}

export function parseHeaders(rawHeaders: string): HTTPHeaderPolicy[] | undefined {
  if (!rawHeaders.trim()) return undefined;
  const lines = rawHeaders.split('\n').filter((l) => l.trim().length > 0);
  const result: HTTPHeaderPolicy[] = [];

  for (const line of lines) {
    const idx = line.indexOf(':');
    if (idx !== -1) {
      const name = line.slice(0, idx).trim();
      const value = line.slice(idx + 1).trim();
      if (name) {
        result.push({ name, value });
      }
    }
  }

  return result.length > 0 ? result : undefined;
}

export function parseTrackers(rawTrackers: string): string[] | undefined {
  if (!rawTrackers.trim()) return undefined;
  const trackers = rawTrackers
    .split('\n')
    .map((t) => t.trim())
    .filter(Boolean);
  return trackers.length > 0 ? trackers : undefined;
}

export interface NetworkPolicyInputs {
  downloadLimitMiB?: string;
  uploadLimitMiB?: string;
  proxyMode?: ProxyChoice;
  proxyProtocol?: ProxyProtocol;
  proxyHost?: string;
  proxyPort?: string;
  proxyUsername?: string;
  proxyPassword?: string;
  userAgent?: string;
  headersRaw?: string;
  maxAttempts?: string;
  retryWaitSeconds?: string;
  connectTimeoutSeconds?: string;
  requestTimeoutSeconds?: string;
  split?: string;
  maxConnectionsPerServer?: string;
  minSplitMiB?: string;
  supportedCapabilities?: {
    downloadLimit?: boolean;
    uploadLimit?: boolean;
    proxy?: boolean;
    userAgent?: boolean;
    customHeaders?: boolean;
    retryPolicy?: boolean;
    timeoutPolicy?: boolean;
    connections?: boolean;
  };
}

/**
 * Contains only what the user chose; everything else keeps following the settings. Some fields can be sent only
 * together: an empty one takes its value from the settings then.
 */
export function buildNetworkPolicy(
  inputs: NetworkPolicyInputs,
  settings?: AppSettings['network'],
): JobNetworkPolicyOverride | undefined {
  const policy: JobNetworkPolicyOverride = {};
  const MIB = 1024 * 1024;
  const caps = inputs.supportedCapabilities ?? {};

  if (caps.downloadLimit !== false && inputs.downloadLimitMiB !== undefined && inputs.downloadLimitMiB !== '') {
    const val = Number(inputs.downloadLimitMiB);
    if (!isNaN(val) && val >= 0) {
      policy.downloadLimitBytesPerSecond = Math.round(val * MIB);
    }
  }

  if (caps.uploadLimit !== false && inputs.uploadLimitMiB !== undefined && inputs.uploadLimitMiB !== '') {
    const val = Number(inputs.uploadLimitMiB);
    if (!isNaN(val) && val >= 0) {
      policy.uploadLimitBytesPerSecond = Math.round(val * MIB);
    }
  }

  if (caps.proxy !== false && inputs.proxyMode) {
    policy.proxy = { mode: inputs.proxyMode };
    if (inputs.proxyMode === 'custom') {
      policy.proxy = {
        mode: 'custom',
        protocol: inputs.proxyProtocol || 'http',
        host: inputs.proxyHost?.trim() || '',
        port: inputs.proxyPort ? Number(inputs.proxyPort) : undefined,
        username: inputs.proxyUsername || undefined,
      };
      if (inputs.proxyPassword) {
        policy.proxyPassword = inputs.proxyPassword;
      }
    }
  }

  if (caps.userAgent !== false && inputs.userAgent && inputs.userAgent.trim().length > 0) {
    policy.userAgent = inputs.userAgent.trim();
  }

  if (caps.customHeaders !== false && inputs.headersRaw) {
    const parsed = parseHeaders(inputs.headersRaw);
    if (parsed) {
      policy.httpHeaders = parsed;
    }
  }

  if (
    caps.retryPolicy !== false &&
    ((inputs.maxAttempts !== undefined && inputs.maxAttempts !== '') ||
      (inputs.retryWaitSeconds !== undefined && inputs.retryWaitSeconds !== ''))
  ) {
    policy.retryPolicy = {
      maxAttempts: Number(inputs.maxAttempts || settings?.retryPolicy.maxAttempts || 0),
      retryWaitSeconds: Number(inputs.retryWaitSeconds || settings?.retryPolicy.retryWaitSeconds || 0),
    };
  }

  if (
    caps.timeoutPolicy !== false &&
    ((inputs.connectTimeoutSeconds !== undefined && inputs.connectTimeoutSeconds !== '') ||
      (inputs.requestTimeoutSeconds !== undefined && inputs.requestTimeoutSeconds !== ''))
  ) {
    policy.timeoutPolicy = {
      connectTimeoutSeconds: Number(inputs.connectTimeoutSeconds || settings?.timeoutPolicy.connectTimeoutSeconds || 0),
      requestTimeoutSeconds: Number(inputs.requestTimeoutSeconds || settings?.timeoutPolicy.requestTimeoutSeconds || 0),
    };
  }

  if (
    caps.connections !== false &&
    ((inputs.split !== undefined && inputs.split !== '') ||
      (inputs.maxConnectionsPerServer !== undefined && inputs.maxConnectionsPerServer !== '') ||
      (inputs.minSplitMiB !== undefined && inputs.minSplitMiB !== ''))
  ) {
    const defaults = connectionDefaults(settings);
    policy.directConnections = {
      split: Number(inputs.split || defaults.split),
      maxConnectionsPerServer: Number(inputs.maxConnectionsPerServer || defaults.maxConnectionsPerServer),
      minSplitSizeBytes: inputs.minSplitMiB ? Math.round(Number(inputs.minSplitMiB) * MIB) : defaults.minSplitSizeBytes,
    };
  }

  return Object.keys(policy).length > 0 ? policy : undefined;
}
