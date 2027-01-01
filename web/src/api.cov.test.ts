import { describe, it, expect, vi, afterEach } from 'vitest';
import * as api from './api';
import type { BackendClient } from './api';
import { httpBackendClient } from './transport';

type Recorder = Record<string, Record<string, ReturnType<typeof vi.fn>>>;

/** Builds a fake client whose every method resolves with a domain.method marker and records its arguments. */
function makeClient(domains: string[]): { client: BackendClient; rec: Recorder } {
  const rec: Recorder = {};
  const client: Record<string, unknown> = {};
  for (const domain of domains) {
    rec[domain] = {};
    client[domain] = new Proxy(
      {},
      {
        get(_t, method: string) {
          if (!rec[domain][method]) {
            rec[domain][method] = vi.fn((..._args: unknown[]) =>
              method === 'subscribeEvents' ? { marker: `${domain}.${method}` } : Promise.resolve(`${domain}.${method}`),
            );
          }
          return rec[domain][method];
        },
      },
    );
  }
  return { client: client as unknown as BackendClient, rec };
}

const ALL = ['jobs', 'queue', 'settings', 'categories', 'tracker', 'mediaAuth', 'sync', 'tools', 'desktopPreferences', 'shutdown', 'supportBundle', 'appInfo'];

afterEach(() => {
  api.resetBackendClient();
});

describe('api facade delegation', () => {
  const file = new File(['x'], 'x.torrent');
  const policy = { mode: 'ratio' } as never;
  const subOpts = { onEvent: () => {} };
  const { signal } = new AbortController();

  const cases: Array<{ fn: () => unknown; domain: string; method: string; args: unknown[] }> = [
    {
      fn: () => api.createJob('s', 'high', 'c', 'd', 'rename', undefined, policy, ['t'], 'aria2'),
      domain: 'jobs', method: 'createJob', args: ['s', 'high', 'c', 'd', 'rename', undefined, policy, ['t'], 'aria2'],
    },
    { fn: () => api.createJob('s'), domain: 'jobs', method: 'createJob', args: ['s', 'normal', undefined, undefined, undefined, undefined, undefined, undefined, undefined] },
    { fn: () => api.createBatchJobs([{ source: 'a' }]), domain: 'jobs', method: 'createBatchJobs', args: [[{ source: 'a' }]] },
    { fn: () => api.bulkAction('cancel', ['a']), domain: 'jobs', method: 'bulkAction', args: ['cancel', ['a']] },
    { fn: () => api.setJobPriority('j', 'low'), domain: 'jobs', method: 'setJobPriority', args: ['j', 'low'] },
    { fn: () => api.getJobs(), domain: 'jobs', method: 'getJobs', args: [] },
    { fn: () => api.getRecoverySummary(), domain: 'jobs', method: 'getRecoverySummary', args: [] },
    { fn: () => api.getJob('j'), domain: 'jobs', method: 'getJob', args: ['j'] },
    { fn: () => api.pauseJob('j'), domain: 'jobs', method: 'pauseJob', args: ['j'] },
    { fn: () => api.resumeJob('j'), domain: 'jobs', method: 'resumeJob', args: ['j'] },
    { fn: () => api.retryJob('j'), domain: 'jobs', method: 'retryJob', args: ['j'] },
    { fn: () => api.replaceJobLink('j', 'l'), domain: 'jobs', method: 'replaceJobLink', args: ['j', 'l'] },
    { fn: () => api.compareJobChecksum('j', 'c', signal), domain: 'jobs', method: 'compareJobChecksum', args: ['j', 'c', signal] },
    { fn: () => api.cancelJob('j'), domain: 'jobs', method: 'cancelJob', args: ['j'] },
    { fn: () => api.deleteJob('j', true), domain: 'jobs', method: 'deleteJob', args: ['j', true] },
    { fn: () => api.selectFormat('j', 'f'), domain: 'jobs', method: 'selectFormat', args: ['j', 'f', undefined] },
    { fn: () => api.openFolder(), domain: 'jobs', method: 'openFolder', args: [] },
    {
      fn: () => api.uploadTorrent(file, 'low', 'c', 'd', undefined, policy, ['t']),
      domain: 'jobs', method: 'uploadTorrent', args: [file, 'low', 'c', 'd', undefined, policy, ['t']],
    },
    { fn: () => api.getTorrentFiles('j'), domain: 'jobs', method: 'getTorrentFiles', args: ['j'] },
    { fn: () => api.startTorrent('j', [], policy), domain: 'jobs', method: 'startTorrent', args: ['j', [], policy] },
    { fn: () => api.stopSeeding('j'), domain: 'jobs', method: 'stopSeeding', args: ['j'] },
    { fn: () => api.getCapabilities(), domain: 'jobs', method: 'getCapabilities', args: [] },
    { fn: () => api.listSharedFolder('f'), domain: 'jobs', method: 'listSharedFolder', args: ['f'] },
    { fn: () => api.resolveCapabilities(['a'], 'aria2'), domain: 'jobs', method: 'resolveCapabilities', args: [['a'], 'aria2'] },
    { fn: () => api.getJobCapabilities('j'), domain: 'jobs', method: 'getJobCapabilities', args: ['j'] },
    { fn: () => api.updateJobNetwork('j', { downloadLimitBytesPerSecond: 1 }), domain: 'jobs', method: 'updateJobNetwork', args: ['j', { downloadLimitBytesPerSecond: 1 }] },
    { fn: () => api.addTorrentTrackers('j', ['t']), domain: 'jobs', method: 'addTorrentTrackers', args: ['j', ['t']] },
    { fn: () => api.updateSeedingPolicy('j', policy), domain: 'jobs', method: 'updateSeedingPolicy', args: ['j', policy] },
    { fn: () => api.getQueueSnapshot(), domain: 'queue', method: 'getSnapshot', args: [] },
    { fn: () => api.reorderQueue('high', ['a']), domain: 'queue', method: 'reorder', args: ['high', ['a']] },
    { fn: () => api.getSettings(), domain: 'settings', method: 'getSettings', args: [] },
    { fn: () => api.updateSettings({} as never), domain: 'settings', method: 'updateSettings', args: [{}] },
    { fn: () => api.getCategories(), domain: 'categories', method: 'getCategories', args: [] },
    { fn: () => api.createCategory({ name: 'n', directory: 'd' }), domain: 'categories', method: 'createCategory', args: [{ name: 'n', directory: 'd' }] },
    { fn: () => api.updateCategory('c', { name: 'n', directory: 'd' }), domain: 'categories', method: 'updateCategory', args: ['c', { name: 'n', directory: 'd' }] },
    { fn: () => api.deleteCategory('c'), domain: 'categories', method: 'deleteCategory', args: ['c'] },
    { fn: () => api.getTrackerSources(), domain: 'tracker', method: 'getSources', args: [] },
    { fn: () => api.createTrackerSource({ name: 'n' } as never), domain: 'tracker', method: 'createSource', args: [{ name: 'n' }] },
    {
      fn: () => api.updateTrackerSource('s', { name: 'n', url: 'u', enabled: true, refreshIntervalSeconds: 1 }),
      domain: 'tracker', method: 'updateSource', args: ['s', { name: 'n', url: 'u', enabled: true, refreshIntervalSeconds: 1 }],
    },
    { fn: () => api.deleteTrackerSource('s'), domain: 'tracker', method: 'deleteSource', args: ['s'] },
    { fn: () => api.refreshTrackerSource('s'), domain: 'tracker', method: 'refreshSource', args: ['s'] },
    { fn: () => api.refreshAllTrackerSources(), domain: 'tracker', method: 'refreshAllSources', args: [] },
    { fn: () => api.getMediaAuth(), domain: 'mediaAuth', method: 'getSettings', args: [] },
    { fn: () => api.updateMediaAuth({} as never), domain: 'mediaAuth', method: 'updateSettings', args: [{}] },
    { fn: () => api.importMediaCookies(file), domain: 'mediaAuth', method: 'importCookies', args: [file] },
    { fn: () => api.deleteMediaCookies(), domain: 'mediaAuth', method: 'deleteCookies', args: [] },
    { fn: () => api.getSyncSnapshot(), domain: 'sync', method: 'getSnapshot', args: [] },
    { fn: () => api.subscribeEvents(subOpts), domain: 'sync', method: 'subscribeEvents', args: [subOpts] },
    { fn: () => api.getYtdlpToolStatus(), domain: 'tools', method: 'getYtdlpStatus', args: [] },
    { fn: () => api.getMediaDependencyStatus(), domain: 'tools', method: 'getMediaDependencies', args: [] },
    { fn: () => api.installYtdlp(), domain: 'tools', method: 'installYtdlp', args: [] },
    { fn: () => api.updateYtdlp(), domain: 'tools', method: 'updateYtdlp', args: [] },
    { fn: () => api.checkYtdlpUpdate(), domain: 'tools', method: 'checkYtdlpUpdate', args: [] },
    { fn: () => api.getDesktopPreferences(), domain: 'desktopPreferences', method: 'getPreferences', args: [] },
    { fn: () => api.setCloseToTray(true), domain: 'desktopPreferences', method: 'setCloseToTray', args: [true] },
    { fn: () => api.setAutostart(false), domain: 'desktopPreferences', method: 'setAutostart', args: [false] },
    { fn: () => api.setKeepAwake(false), domain: 'desktopPreferences', method: 'setKeepAwake', args: [false] },
    { fn: () => api.setNotifications(false), domain: 'desktopPreferences', method: 'setNotifications', args: [false] },
    { fn: () => api.getShutdownPlan(), domain: 'shutdown', method: 'getPlan', args: [] },
    { fn: () => api.setShutdownPlan(true), domain: 'shutdown', method: 'setPlan', args: [true] },
    { fn: () => api.shutDownNow(), domain: 'shutdown', method: 'shutDownNow', args: [] },
    { fn: () => api.exportSupportBundle(), domain: 'supportBundle', method: 'exportBundle', args: [] },
  ];

  it.each(cases.map((c) => ({ ...c, label: `${c.domain}.${c.method}` })))(
    'routes to $label with the given arguments',
    async ({ fn, domain, method, args }) => {
      const { client, rec } = makeClient(ALL);
      api.setBackendClient(client);
      const result = await fn();
      expect(rec[domain][method]).toHaveBeenCalledTimes(1);
      expect(rec[domain][method]).toHaveBeenCalledWith(...args);
      if (method === 'subscribeEvents') {
        expect(result).toEqual({ marker: 'sync.subscribeEvents' });
      } else {
        expect(result).toBe(`${domain}.${method}`);
      }
    },
  );

  it('getBackendClient returns the installed client and reset restores HTTP', () => {
    const { client } = makeClient(ALL);
    api.setBackendClient(client);
    expect(api.getBackendClient()).toBe(client);
    api.resetBackendClient();
    expect(api.getBackendClient()).toBe(httpBackendClient);
  });
});

describe('api optional capabilities', () => {
  it('managed tool calls reject with a clear error when the client has no tools domain', async () => {
    const { client } = makeClient(['jobs']);
    api.setBackendClient(client);
    expect(api.hasManagedToolSupport()).toBe(false);
    for (const fn of [api.getYtdlpToolStatus, api.getMediaDependencyStatus, api.installYtdlp, api.updateYtdlp, api.checkYtdlpUpdate]) {
      await expect(fn()).rejects.toThrow('Managed tool operations are not available in this mode.');
    }
  });

  it('reports managed tool and support bundle support when present', () => {
    const { client } = makeClient(ALL);
    api.setBackendClient(client);
    expect(api.hasManagedToolSupport()).toBe(true);
    expect(api.hasSupportBundle()).toBe(true);
    expect(api.hasShutdown()).toBe(true);
  });

  it('desktop preference and support bundle calls resolve null without those domains', async () => {
    const { client } = makeClient(['jobs']);
    api.setBackendClient(client);
    expect(api.hasSupportBundle()).toBe(false);
    await expect(api.getDesktopPreferences()).resolves.toBeNull();
    await expect(api.setCloseToTray(true)).resolves.toBeNull();
    await expect(api.setAutostart(true)).resolves.toBeNull();
    await expect(api.setKeepAwake(true)).resolves.toBeNull();
    await expect(api.setNotifications(true)).resolves.toBeNull();
    await expect(api.exportSupportBundle()).resolves.toBeNull();
  });

  it('the browser version has no plan to shut the PC down and cannot do it', async () => {
    const { client } = makeClient(['jobs']);
    api.setBackendClient(client);
    expect(api.hasShutdown()).toBe(false);
    await expect(api.getShutdownPlan()).resolves.toBeNull();
    const listener = vi.fn();
    api.onShutdownPlanChanged(listener)();
    expect(listener).not.toHaveBeenCalled();
    for (const fn of [() => api.setShutdownPlan(true), api.shutDownNow]) {
      await expect(fn()).rejects.toThrow('The PC cannot be shut down from the browser.');
    }
  });

  it.each([
    { label: 'no appInfo domain', appInfo: undefined, expected: null },
    { label: 'trimmed version', appInfo: { getVersion: async () => '  v1.2.3 \n' }, expected: 'v1.2.3' },
    { label: 'blank version', appInfo: { getVersion: async () => '   ' }, expected: null },
    { label: 'null version', appInfo: { getVersion: async () => null }, expected: null },
    { label: 'rejected call', appInfo: { getVersion: async () => { throw new Error('ipc'); } }, expected: null },
  ])('getAppVersion: $label', async ({ appInfo, expected }) => {
    api.setBackendClient({ appInfo } as unknown as BackendClient);
    await expect(api.getAppVersion()).resolves.toBe(expected);
  });
});
