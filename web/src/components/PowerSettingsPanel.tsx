import React, { useCallback, useEffect, useRef, useState } from 'react';
import type { AppSettings, DirectEngine, ProxyMode, ProxyProtocol, SeedingMode, SeedingPolicy, TorrentEngine, TrackerSource, UpdateSettingsPayload } from '../types';
import { createTrackerSource, deleteTrackerSource, getSettings, getTrackerSources, refreshAllTrackerSources, refreshTrackerSource, updateTrackerSource } from '../api';
import { cx, directEngineInUse } from '../downloadUi';
import { DEFAULT_CONNECTIONS } from './download-form/downloadPolicy';

interface Props {
  settings: AppSettings | null;
  onSave: (payload: UpdateSettingsPayload) => Promise<void>;
  // 'none' keeps the panel mounted (so unsaved edits survive tab switches) while every section is hidden.
  activeSection?: 'all' | 'network' | 'direct' | 'torrents' | 'trackers' | 'none';
  onDirtyChange?: (dirty: boolean) => void;
  onTrackersDirtyChange?: (dirty: boolean) => void;
}

// Sections whose fields are persisted together by the single "Save network controls" action.
const SAVED_TOGETHER = ['all', 'network', 'direct', 'torrents'] as const;

const MIB = 1 << 20;
const DEFAULT_QBIT_URL = 'http://127.0.0.1:8081';
const DEFAULT_QBIT_USERNAME = 'admin';

const DIRECT_ENGINES: readonly { value: DirectEngine; label: string; text: string }[] = [
  { value: 'native_http', label: 'Built-in engine', text: 'Faster for large files. Nothing else has to be installed.' },
  { value: 'aria2', label: 'aria2', text: 'Faster for many small files. You install aria2 yourself and keep it running.' },
];

interface LimitFieldProps {
  label: string;
  bytesPerSecond: number;
  onChange: (bytesPerSecond: number) => void;
  disabled?: boolean;
}

/** A speed limit in MiB/s. The stored number of bytes stays exactly the same as long as the field is not changed. */
const LimitField: React.FC<LimitFieldProps> = ({ label, bytesPerSecond, onChange, disabled }) => {
  const [original] = useState(() => ({ bytesPerSecond, text: String(Number((bytesPerSecond / MIB).toPrecision(4))) }));
  const [text, setText] = useState(original.text);
  return (
    <label>{label} (MiB/s, 0 = no limit)<input type="number" min="0" step="any" value={text} onChange={(event) => {
      const next = event.target.value;
      setText(next);
      onChange(next === original.text ? original.bytesPerSecond : Math.round(Number(next) * MIB));
    }} disabled={disabled} /></label>
  );
};

interface TrackerSourceRowProps {
  source: TrackerSource;
  onChanged: (source: TrackerSource) => void;
  onDeleted: (id: string) => void;
  onError: (message: string) => void;
  onDirtyChange: (id: string, dirty: boolean) => void;
}

const TrackerSourceRow: React.FC<TrackerSourceRowProps> = ({ source, onChanged, onDeleted, onError, onDirtyChange }) => {
  const [name, setName] = useState(source.name);
  const [url, setURL] = useState(source.url);
  const [enabled, setEnabled] = useState(source.enabled);
  const [interval, setInterval] = useState(source.refreshIntervalSeconds);
  const dirty = name !== source.name || url !== source.url || interval !== source.refreshIntervalSeconds;
  useEffect(() => {
    onDirtyChange(source.id, dirty);
    return () => onDirtyChange(source.id, false);
  }, [source.id, dirty, onDirtyChange]);
  const save = async (nextEnabled = enabled) => {
    const updated = await updateTrackerSource(source.id, {
      name, url, enabled: nextEnabled, refreshIntervalSeconds: interval,
    });
    setName(updated.name);
    setURL(updated.url);
    setEnabled(updated.enabled);
    setInterval(updated.refreshIntervalSeconds);
    onChanged(updated);
  };
  return (
    <div className="tracker-source-row">
      <div className="power-grid tracker-source-fields">
        <label>Name<input aria-label={`Tracker name ${source.name}`} value={name} onChange={(event) => setName(event.target.value)} /></label>
        <label>HTTP(S) list URL<input aria-label={`Tracker URL ${source.name}`} value={url} onChange={(event) => setURL(event.target.value)} /></label>
        <label>Refresh interval (seconds)<input aria-label={`Refresh interval ${source.name}`} type="number" min="900" max="2592000" value={interval} onChange={(event) => setInterval(Number(event.target.value))} /></label>
        <label><input aria-label={`Enabled ${source.name}`} type="checkbox" checked={enabled} onChange={(event) => {
          const next = event.target.checked;
          setEnabled(next);
          save(next).catch((error) => {
            setEnabled(enabled);
            onError(error.message);
          });
        }} /> Enabled</label>
      </div>
      <div className="setting-hint">
        {source.trackerCount} trackers · Last checked: {source.lastCheckedAt ? new Date(source.lastCheckedAt).toLocaleString() : 'Never'}
        {' · '}Last successful refresh: {source.lastSuccessAt ? new Date(source.lastSuccessAt).toLocaleString() : 'Never'}
        {source.lastError ? ` · Last error: ${source.lastError}` : ''}
      </div>
      <span>
        <button type="button" className="btn btn-sm btn-secondary" onClick={() => save().catch((error) => onError(error.message))}>Save</button>{' '}
        <button type="button" className="btn btn-sm btn-secondary" onClick={() => refreshTrackerSource(source.id).then(onChanged).catch((error) => onError(error.message))}>Refresh</button>{' '}
        <button type="button" className="btn btn-sm btn-danger" onClick={() => deleteTrackerSource(source.id).then(() => onDeleted(source.id)).catch((error) => onError(error.message))}>Delete</button>
      </span>
    </div>
  );
};

export const PowerSettingsPanel: React.FC<Props> = ({ settings, onSave, activeSection = 'all', onDirtyChange, onTrackersDirtyChange }) => {
  const network = settings?.network;
  const torrent = settings?.torrent;
  const [globalLimit, setGlobalLimit] = useState(network?.globalDownloadLimitBytesPerSecond ?? 0);
  const [proxyMode, setProxyMode] = useState<ProxyMode>(network?.proxy.mode ?? 'disabled');
  const [proxyProtocol, setProxyProtocol] = useState<ProxyProtocol>(network?.proxy.protocol ?? 'http');
  const [proxyHost, setProxyHost] = useState(network?.proxy.host ?? '');
  const [proxyPort, setProxyPort] = useState(network?.proxy.port ?? 8080);
  const [proxyUsername, setProxyUsername] = useState(network?.proxy.username ?? '');
  const [proxyPassword, setProxyPassword] = useState('');
  const [clearPassword, setClearPassword] = useState(false);
  const [userAgent, setUserAgent] = useState(network?.userAgent ?? '');
  const [headerLines, setHeaderLines] = useState((network?.httpHeaders ?? []).map((header) =>
    `${header.name}: ${header.sensitive && header.hasValue ? '<configured>' : (header.value ?? '')}`
  ).join('\n'));
  const [maxAttempts, setMaxAttempts] = useState(network?.retryPolicy.maxAttempts ?? 0);
  const [retryWait, setRetryWait] = useState(network?.retryPolicy.retryWaitSeconds ?? 0);
  const [connectTimeout, setConnectTimeout] = useState(network?.timeoutPolicy.connectTimeoutSeconds ?? 0);
  const [requestTimeout, setRequestTimeout] = useState(network?.timeoutPolicy.requestTimeoutSeconds ?? 0);
  const [split, setSplit] = useState(network?.directConnections.split ?? DEFAULT_CONNECTIONS.split);
  const [connections, setConnections] = useState(network?.directConnections.maxConnectionsPerServer ?? DEFAULT_CONNECTIONS.maxConnectionsPerServer);
  const [minSplitMiB, setMinSplitMiB] = useState((network?.directConnections.minSplitSizeBytes ?? DEFAULT_CONNECTIONS.minSplitMiB << 20) / (1 << 20));
  const [directEngine, setDirectEngine] = useState<DirectEngine>((network?.directEngine ?? '') as DirectEngine);
  const [aria2, setAria2] = useState(settings?.aria2);
  const [torrentEngine, setTorrentEngine] = useState<TorrentEngine>(network?.torrentEngine ?? '');
  const [torrentDownload, setTorrentDownload] = useState(torrent?.downloadLimitBytesPerSecond ?? 0);
  const [torrentUpload, setTorrentUpload] = useState(torrent?.uploadLimitBytesPerSecond ?? 0);
  const [seedingMode, setSeedingMode] = useState<SeedingMode>(torrent?.seedingPolicy.mode ?? 'none');
  const [seedRatio, setSeedRatio] = useState(torrent?.seedingPolicy.ratioLimit ?? 1);
  const [seedHours, setSeedHours] = useState((torrent?.seedingPolicy.timeLimitSeconds ?? 86400) / 3600);
  const [autoTrackers, setAutoTrackers] = useState(torrent?.applyTrackerSubscriptionsToNewTorrents ?? false);
  const qbit = settings?.qbittorrent;
  const [qbitURL, setQBitURL] = useState(qbit?.url ?? DEFAULT_QBIT_URL);
  const [qbitUsername, setQBitUsername] = useState(qbit?.username ?? DEFAULT_QBIT_USERNAME);
  const [qbitPassword, setQBitPassword] = useState('');
  const [clearQBitPassword, setClearQBitPassword] = useState(false);
  const [sources, setSources] = useState<TrackerSource[]>([]);
  const [sourceName, setSourceName] = useState('');
  const [sourceURL, setSourceURL] = useState('');
  const [sourceEnabled, setSourceEnabled] = useState(true);
  const [sourceInterval, setSourceInterval] = useState(3600);
  const [status, setStatus] = useState('');
  const [trackerStatus, setTrackerStatus] = useState('');
  const [saveState, setSaveState] = useState<'idle' | 'saving' | 'saved' | 'error'>('idle');

  // Unsaved-change tracking for the fields saved together. Secrets contribute only "was something entered".
  const snapshot = JSON.stringify([
    globalLimit, proxyMode, proxyProtocol, proxyHost, proxyPort, proxyUsername, proxyPassword !== '', clearPassword,
    userAgent, headerLines, maxAttempts, retryWait, connectTimeout, requestTimeout, split, connections, minSplitMiB, directEngine, torrentEngine,
    torrentDownload, torrentUpload, seedingMode, seedRatio, seedHours, autoTrackers,
    qbitURL, qbitUsername, qbitPassword !== '', clearQBitPassword,
  ]);
  const baselineRef = useRef(snapshot);
  const [resyncBaseline, setResyncBaseline] = useState(false);
  useEffect(() => {
    if (resyncBaseline) {
      baselineRef.current = snapshot;
      setResyncBaseline(false);
    }
  }, [resyncBaseline, snapshot]);
  const dirty = !resyncBaseline && snapshot !== baselineRef.current;
  useEffect(() => { onDirtyChange?.(dirty); }, [dirty, onDirtyChange]);

  // Only what GoDownloader already knows: reading the settings does not contact aria2.
  useEffect(() => {
    if (activeSection !== 'direct') return;
    let current = true;
    getSettings().then((latest) => { if (current) setAria2(latest.aria2); }).catch(() => {});
    return () => { current = false; };
  }, [activeSection, settings]);

  useEffect(() => {
    getTrackerSources().then(setSources).catch(() => setSources([]));
  }, []);

  const [editedRows, setEditedRows] = useState<ReadonlySet<string>>(new Set());
  const markRow = useCallback((id: string, edited: boolean) => {
    setEditedRows((rows) => {
      if (rows.has(id) === edited) return rows;
      const next = new Set(rows);
      if (edited) next.add(id);
      else next.delete(id);
      return next;
    });
  }, []);
  const trackersDirty = editedRows.size > 0 || sourceName !== '' || sourceURL !== '';
  useEffect(() => { onTrackersDirtyChange?.(trackersDirty); }, [trackersDirty, onTrackersDirtyChange]);

  // Only a changed value is taken over: saving another group sends the same values again and must not undo edits here.
  const savedQBitURL = qbit?.url;
  const savedQBitUsername = qbit?.username;
  useEffect(() => {
    if (savedQBitURL !== undefined) setQBitURL(savedQBitURL);
  }, [savedQBitURL]);
  useEffect(() => {
    if (savedQBitUsername !== undefined) setQBitUsername(savedQBitUsername);
  }, [savedQBitUsername]);

  const shownDirectEngine = directEngine || directEngineInUse({ directEngineAutomatic: settings?.directEngineAutomatic });
  const automaticTorrentEngine = settings?.torrentEngineAutomatic || 'qbittorrent';
  const builtInTorrents = (torrentEngine || automaticTorrentEngine) === 'torrent';
  // Someone who used qBittorrent before can still have torrents there.
  const showQBit = !builtInTorrents || automaticTorrentEngine === 'qbittorrent';

  const savePower = async () => {
    // Only when changed: a stored connection means that the user works with qBittorrent.
    const qbitChanged = qbitURL !== (qbit?.url ?? DEFAULT_QBIT_URL) || qbitUsername !== (qbit?.username ?? DEFAULT_QBIT_USERNAME)
      || qbitPassword !== '' || clearQBitPassword;
    const seedingPolicy: SeedingPolicy = { mode: seedingMode };
    if (seedingMode === 'ratio' || seedingMode === 'ratio_or_duration') seedingPolicy.ratioLimit = seedRatio;
    if (seedingMode === 'duration' || seedingMode === 'ratio_or_duration') seedingPolicy.timeLimitSeconds = Math.round(seedHours * 3600);
    await onSave({
      network: {
        globalDownloadLimitBytesPerSecond: globalLimit,
        proxy: proxyMode === 'custom'
          ? { mode: proxyMode, protocol: proxyProtocol, host: proxyHost, port: proxyPort, username: proxyUsername }
          : { mode: proxyMode },
        proxyPassword: proxyPassword || undefined,
        clearProxyPassword: clearPassword,
        userAgent,
        httpHeaders: headerLines.split('\n').map((line) => line.trim()).filter(Boolean).map((line) => {
          const separator = line.indexOf(':');
          const name = line.slice(0, separator).trim();
          const value = line.slice(separator + 1).trim();
          if (value === '<configured>') return { name, hasValue: true, sensitive: true };
          if (value === '<clear>') return { name, clearValue: true };
          return { name, value };
        }),
        retryPolicy: { maxAttempts, retryWaitSeconds: retryWait },
        timeoutPolicy: { connectTimeoutSeconds: connectTimeout, requestTimeoutSeconds: requestTimeout },
        directConnections: { split, maxConnectionsPerServer: connections, minSplitSizeBytes: Math.round(minSplitMiB * (1 << 20)) },
        directEngine,
        torrentEngine,
      },
      torrent: {
        downloadLimitBytesPerSecond: torrentDownload,
        uploadLimitBytesPerSecond: torrentUpload,
        seedingPolicy,
        applyTrackerSubscriptionsToNewTorrents: autoTrackers,
        manageQBitGlobalNetworkSettings: false,
      },
      ...(qbitChanged && {
        qbittorrent: {
          url: qbitURL,
          username: qbitUsername,
          password: qbitPassword || undefined,
          clearPassword: clearQBitPassword,
        },
      }),
    });
    setProxyPassword('');
    setClearPassword(false);
    setQBitPassword('');
    setClearQBitPassword(false);
    setStatus(qbitChanged ? 'Settings saved. Restart GoDownloader to apply qBittorrent connection changes.' : 'Settings saved.');
  };

  const handleSave = async () => {
    setSaveState('saving');
    setStatus('');
    try {
      await savePower();
      setSaveState('saved');
      setResyncBaseline(true);
    } catch (error) {
      // Nothing was persisted (the backend validates the whole request first); keep the edits and say so.
      setSaveState('error');
      setStatus(`Settings were not saved: ${error instanceof Error ? error.message : String(error)}`);
    }
  };

  const addSource = async () => {
    const source = await createTrackerSource({
      name: sourceName, url: sourceURL, enabled: sourceEnabled, refreshIntervalSeconds: sourceInterval,
    });
    setSources((current) => [...current, source]);
    setSourceName('');
    setSourceURL('');
    setSourceEnabled(true);
    setSourceInterval(3600);
  };

  return (
    <>
      <fieldset disabled={saveState === 'saving'} className="contents">
      <section className="setting-section" hidden={activeSection !== 'all' && activeSection !== 'network'}>
        <h4>Network</h4>
        <div className="power-grid">
          <LimitField label="Global download limit" bytesPerSecond={globalLimit} onChange={setGlobalLimit} disabled={settings?.overrides?.['network.globalDownloadLimitBytesPerSecond']} />
          <label>Proxy mode<select value={proxyMode} onChange={(e) => setProxyMode(e.target.value as ProxyMode)} disabled={settings?.overrides?.['network.proxy']}><option value="disabled">Disabled</option><option value="system">System</option><option value="custom">Custom</option></select></label>
          {proxyMode === 'custom' && <>
            <label>Protocol<select value={proxyProtocol} onChange={(e) => setProxyProtocol(e.target.value as ProxyProtocol)}><option value="http">HTTP</option><option value="https">HTTPS</option><option value="socks5">SOCKS5</option></select></label>
            <label>Host<input value={proxyHost} onChange={(e) => setProxyHost(e.target.value)} /></label>
            <label>Port<input type="number" min="1" max="65535" value={proxyPort} onChange={(e) => setProxyPort(Number(e.target.value))} /></label>
            <label>Username<input value={proxyUsername} onChange={(e) => setProxyUsername(e.target.value)} /></label>
          </>}
          <label>Proxy password <span className="secret-state">{network?.proxy.hasPassword ? 'Configured' : 'Not configured'}</span><input type="password" value={proxyPassword} onChange={(e) => { setProxyPassword(e.target.value); setClearPassword(false); }} placeholder={network?.proxy.hasPassword ? 'Replace' : 'Set password'} /></label>
          {network?.proxy.hasPassword && <label><input type="checkbox" checked={clearPassword} onChange={(e) => { setClearPassword(e.target.checked); if (e.target.checked) setProxyPassword(''); }} /> Clear configured password</label>}
          <label>User-Agent<input value={userAgent} onChange={(e) => setUserAgent(e.target.value)} disabled={settings?.overrides?.['network.userAgent']} /></label>
          <label style={{ gridColumn: '1 / -1' }}>HTTP headers<textarea value={headerLines} onChange={(e) => setHeaderLines(e.target.value)} placeholder="Name: value" /><span className="setting-hint">Sensitive values show as &lt;configured&gt;. Replace that marker with a new value, or use &lt;clear&gt;.</span></label>
          <label>Retry attempts<input type="number" min="0" max="100" value={maxAttempts} onChange={(e) => setMaxAttempts(Number(e.target.value))} /></label>
          <label>Retry wait (seconds)<input type="number" min="0" max="3600" value={retryWait} onChange={(e) => setRetryWait(Number(e.target.value))} /></label>
          <label>Connect timeout (seconds)<input type="number" min="0" max="86400" value={connectTimeout} onChange={(e) => setConnectTimeout(Number(e.target.value))} /></label>
          <label>Request timeout (seconds)<input type="number" min="0" max="86400" value={requestTimeout} onChange={(e) => setRequestTimeout(Number(e.target.value))} /></label>
        </div>
      </section>
      <section className="setting-section" hidden={activeSection !== 'all' && activeSection !== 'direct'}>
        <h4>Direct Downloads</h4>
        <div role="radiogroup" aria-label="Download engine" className="mt-3 grid gap-3 sm:grid-cols-2">
          {DIRECT_ENGINES.map(({ value, label, text }) => (
            <label
              key={value}
              className={cx(
                'flex cursor-pointer items-start gap-2 rounded-lg border p-3.5 transition-colors',
                shownDirectEngine === value ? 'border-primary bg-primary/5' : 'border-border bg-surface hover:bg-surface-2',
              )}
            >
              <input
                type="radio"
                name="direct-engine"
                aria-label={label}
                aria-describedby={`direct-engine-${value}`}
                value={value}
                checked={shownDirectEngine === value}
                onChange={() => setDirectEngine(value)}
                className="mt-0.5 size-4 shrink-0 text-primary"
              />
              <span id={`direct-engine-${value}`} className="space-y-1 text-xs text-muted-foreground">
                <span className="block text-sm font-medium text-foreground">{label}</span>
                <span className="block">{text}</span>
                {value === 'aria2' && aria2 && (
                  <span className="block" data-testid="aria2-state">
                    {aria2.ready ? 'Ready' : 'Not ready'} when last checked ({new Date(aria2.checkedAt).toLocaleString([], { dateStyle: 'short', timeStyle: 'short' })}).
                  </span>
                )}
              </span>
            </label>
          ))}
        </div>
        <span className="setting-hint" style={{ display: 'block', marginTop: '8px' }} data-testid="direct-engine-hint">
          For new web links. You can choose the other engine for a single download in its options. Downloads in the list keep
          their engine. FTP and Google Drive links always use the built-in engine.
          {shownDirectEngine === 'aria2' && ' aria2 works only with HTTP proxies, and an expired link cannot be replaced later.'}
          {shownDirectEngine === 'aria2' && proxyMode === 'system' && ' It does not use the proxy that is set in Windows.'}
        </span>
        <div className="power-grid">
          <label>Splits<input type="number" min="1" max="16" value={split} onChange={(e) => setSplit(Number(e.target.value))} /></label>
          <label>Connections/server<input type="number" min="1" max="16" value={connections} onChange={(e) => setConnections(Number(e.target.value))} /></label>
          <label>Minimum split (MiB)<input type="number" min="1" max="1024" value={minSplitMiB} onChange={(e) => setMinSplitMiB(Number(e.target.value))} /></label>
        </div>
      </section>
      <section className="setting-section" hidden={activeSection !== 'all' && activeSection !== 'torrents'}>
        <h4>Torrents</h4>
        <div className="power-grid">
          <label>Torrent engine
            <select aria-label="Torrent engine" value={torrentEngine} onChange={(e) => setTorrentEngine(e.target.value as TorrentEngine)}>
              <option value="">Automatic (now: {automaticTorrentEngine === 'torrent' ? 'built-in' : 'qBittorrent'})</option>
              <option value="torrent">Built-in</option>
              <option value="qbittorrent">qBittorrent (needs a running qBittorrent)</option>
            </select>
          </label>
          <LimitField label="Download limit" bytesPerSecond={torrentDownload} onChange={setTorrentDownload} />
          <LimitField label="Upload limit" bytesPerSecond={torrentUpload} onChange={setTorrentUpload} />
          <label>Default seeding policy<select value={seedingMode} onChange={(e) => setSeedingMode(e.target.value as SeedingMode)}><option value="none">None</option><option value="unlimited">Unlimited</option><option value="ratio">Ratio</option><option value="duration">Duration</option><option value="ratio_or_duration">Ratio or duration</option></select></label>
          {(seedingMode === 'ratio' || seedingMode === 'ratio_or_duration') && <label>Ratio target<input type="number" min="0.01" max="1000" value={seedRatio} onChange={(e) => setSeedRatio(Number(e.target.value))} /></label>}
          {(seedingMode === 'duration' || seedingMode === 'ratio_or_duration') && <label>Active hours<input type="number" min="0.01" value={seedHours} onChange={(e) => setSeedHours(Number(e.target.value))} /></label>}
          <label><input type="checkbox" checked={autoTrackers} onChange={(e) => setAutoTrackers(e.target.checked)} /> Apply subscriptions to new public torrents</label>
          {showQBit && <div style={{ gridColumn: '1 / -1' }}>
            <label style={{ display: 'flex', alignItems: 'center', gap: '8px' }}>
              <input type="checkbox" checked={false} disabled={true} />
              Manage dedicated qB global network settings
            </label>
            <span className="setting-hint" style={{ display: 'block', marginTop: '4px' }}>
              Global qBittorrent network settings are unavailable while using a shared, user-managed qBittorrent instance.
            </span>
          </div>}
        </div>
        <span className="setting-hint" style={{ display: 'block', marginTop: '4px' }} data-testid="torrent-engine-hint">
          {builtInTorrents
            ? "New torrents use GoDownloader's built-in engine, so nothing has to be installed. It uses the proxy of the Network settings, not a proxy or VPN that is set in qBittorrent. Existing torrents keep their engine."
            : 'New torrents are added to qBittorrent, which uses its own proxy and connection settings. Existing torrents keep their engine.'}
          {torrentEngine === '' && !builtInTorrents && ' Automatic means qBittorrent for you because you already use it with GoDownloader.'}
        </span>

        {showQBit && <>
        <h5 style={{ marginTop: '16px', marginBottom: '8px' }}>qBittorrent Connection</h5>
        <div className="power-grid">
          <label>
            Web API endpoint URL
            {qbit?.urlEnvironmentOverride && <span className="setting-hint" style={{ marginLeft: '8px' }}>(Overridden by QBIT_URL)</span>}
            <input
              type="text"
              aria-label="qBittorrent Web API endpoint URL"
              value={qbitURL}
              onChange={(e) => setQBitURL(e.target.value)}
              disabled={qbit?.urlEnvironmentOverride}
              placeholder="http://127.0.0.1:8081"
            />
          </label>
          <label>
            Username
            {qbit?.usernameEnvironmentOverride && <span className="setting-hint" style={{ marginLeft: '8px' }}>(Overridden by QBIT_USERNAME)</span>}
            <input
              type="text"
              aria-label="qBittorrent username"
              value={qbitUsername}
              onChange={(e) => setQBitUsername(e.target.value)}
              disabled={qbit?.usernameEnvironmentOverride}
              placeholder="admin"
            />
          </label>
          <label>
            Password <span className="secret-state">{qbit?.hasPassword ? 'Configured' : 'Not configured'}</span>
            {qbit?.passwordEnvironmentOverride && <span className="setting-hint" style={{ marginLeft: '8px' }}>(Overridden by QBIT_PASSWORD)</span>}
            <input
              type="password"
              aria-label="qBittorrent password"
              value={qbitPassword}
              onChange={(e) => { setQBitPassword(e.target.value); setClearQBitPassword(false); }}
              disabled={qbit?.passwordEnvironmentOverride}
              placeholder={qbit?.hasPassword ? 'Leave blank to keep unchanged' : 'Set password'}
            />
          </label>
          {qbit?.hasPassword && !qbit?.passwordEnvironmentOverride && (
            <label style={{ gridColumn: '1 / -1' }}>
              <input
                type="checkbox"
                aria-label="Clear configured qBittorrent password"
                checked={clearQBitPassword}
                onChange={(e) => {
                  setClearQBitPassword(e.target.checked);
                  if (e.target.checked) setQBitPassword('');
                }}
              />
              Clear configured qBittorrent password
            </label>
          )}
        </div>
        {builtInTorrents && <span className="setting-hint">Only torrents that were added with qBittorrent use this connection.</span>}
        </>}
      </section>
      </fieldset>
      {/* One save bar for the Network, Direct Downloads and Torrents tabs: all three are persisted by one request. */}
      <div className="setting-section" hidden={!(SAVED_TOGETHER as readonly string[]).includes(activeSection)}>
        <span className="setting-hint" style={{ display: 'block' }}>Saves the Network, Direct Downloads and Torrents settings together.</span>
        {dirty && saveState !== 'saving' && <div className="setting-notice" role="status">Unsaved changes. They are not applied until you save.</div>}
        <button type="button" className="btn btn-primary" onClick={() => void handleSave()} disabled={saveState === 'saving'} style={{ marginTop: '12px' }}>{saveState === 'saving' ? 'Saving…' : 'Save network controls'}</button>
        {status && saveState !== 'saving' && <div className="setting-notice" role={saveState === 'error' ? 'alert' : 'status'}>{status}</div>}
      </div>
      <section className="setting-section" hidden={activeSection !== 'all' && activeSection !== 'trackers'}>
        <h4>Tracker Sources</h4>
        {sources.map((source) => <TrackerSourceRow
          key={source.id}
          source={source}
          onChanged={(updated) => setSources((all) => all.map((item) => item.id === updated.id ? updated : item))}
          onDeleted={(id) => setSources((all) => all.filter((item) => item.id !== id))}
          onError={setTrackerStatus}
          onDirtyChange={markRow}
        />)}
        <div className="power-grid">
          <label>Name<input aria-label="New tracker source name" value={sourceName} onChange={(e) => setSourceName(e.target.value)} /></label>
          <label>HTTP(S) list URL<input aria-label="New tracker source URL" value={sourceURL} onChange={(e) => setSourceURL(e.target.value)} /></label>
          <label>Refresh interval (seconds)<input aria-label="New tracker refresh interval" type="number" min="900" max="2592000" value={sourceInterval} onChange={(e) => setSourceInterval(Number(e.target.value))} /></label>
          <label><input aria-label="New tracker source enabled" type="checkbox" checked={sourceEnabled} onChange={(e) => setSourceEnabled(e.target.checked)} /> Enabled</label>
        </div>
        <button type="button" className="btn btn-secondary" onClick={() => addSource().catch((error) => setTrackerStatus(error.message))}>Add source</button>{' '}
        <button type="button" className="btn btn-secondary" onClick={() => refreshAllTrackerSources().then(() => getTrackerSources().then(setSources)).catch((error) => setTrackerStatus(error.message))}>Refresh all</button>
        {trackerStatus && <div className="setting-notice" role="alert">{trackerStatus}</div>}
      </section>
    </>
  );
};
