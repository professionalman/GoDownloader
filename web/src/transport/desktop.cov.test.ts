import { describe, expect, it, vi, beforeEach } from 'vitest';
import { DesktopBackendClient, DesktopEventSubscription, wrapIpcError } from './desktop';
import { ApiResponseError } from './types';
import * as DesktopService from '../bindings/downloader/cmd/desktop/desktopservice';
import { Events } from '@wailsio/runtime';

vi.mock('@wailsio/runtime', () => ({
  Events: { On: vi.fn() },
}));

vi.mock('../bindings/downloader/cmd/desktop/desktopservice', () => {
  const names = [
    'GetJobs', 'GetJob', 'GetRecoverySummary', 'CreateJob', 'CreateBatchJobs', 'PauseJob', 'ResumeJob', 'RetryJob',
    'ReplaceJobLink', 'CompareJobChecksum', 'SetNotifications',
    'CancelJob', 'DeleteJob', 'BulkAction', 'SetJobPriority', 'SelectFormat', 'UploadTorrent', 'GetTorrentFiles',
    'StartTorrent', 'StopSeeding', 'GetCapabilities', 'ResolveCapabilities', 'GetJobCapabilities', 'UpdateJobNetwork',
    'AddTorrentTrackers', 'UpdateSeedingPolicy', 'OpenFolder', 'GetQueueSnapshot', 'ReorderQueue', 'GetSettings',
    'UpdateSettings', 'GetCategories', 'CreateCategory', 'UpdateCategory', 'DeleteCategory', 'GetTrackerSources',
    'CreateTrackerSource', 'UpdateTrackerSource', 'DeleteTrackerSource', 'RefreshTrackerSource',
    'RefreshAllTrackerSources', 'GetMediaAuthSettings', 'UpdateMediaAuthSettings', 'ImportMediaCookies',
    'DeleteMediaCookies', 'GetSyncSnapshot', 'GetEventsAfter', 'GetYtdlpToolStatus', 'GetMediaDependencyStatus',
    'InstallYtdlp', 'UpdateYtdlp', 'CheckYtdlpUpdate', 'GetDesktopPreferences', 'SetCloseToTray', 'SetAutostart',
    'ExportSupportBundle', 'GetAppVersion', 'RecordDiagnosticDelivery', 'RecordStateSyncCompleted',
    'PickFolder', 'ShowJobFile', 'GetBrowserSettings', 'SetBrowserConnected', 'OpenExtensionFolder', 'ListSharedFolder',
    'TakeFolderLink', 'SetKeepAwake', 'GetShutdownPlan', 'SetShutdownPlan', 'ShutDownNow',
  ];
  return Object.fromEntries(names.map((n) => [n, vi.fn()]));
});

const svc = DesktopService as unknown as Record<string, ReturnType<typeof vi.fn>>;

beforeEach(() => {
  vi.clearAllMocks();
  for (const fn of Object.values(svc)) fn.mockReset();
  svc.RecordDiagnosticDelivery.mockResolvedValue(undefined);
  svc.RecordStateSyncCompleted.mockResolvedValue(undefined);
});

describe('folder links from a browser', () => {
  it('are taken when the window opens and at each event', async () => {
    const stop = vi.fn();
    vi.mocked(Events.On).mockReturnValue(stop as never);
    svc.TakeFolderLink.mockResolvedValueOnce('first').mockResolvedValueOnce('').mockRejectedValueOnce(new Error('x')).mockResolvedValue('second');
    const listener = vi.fn();
    expect(new DesktopBackendClient().browsers.onFolderLink(listener)).toBe(stop);
    await vi.waitFor(() => expect(listener.mock.calls).toEqual([['first']]));
    const [name, clicked] = vi.mocked(Events.On).mock.calls[0];
    expect(name).toBe('godownloader.folder');
    for (let i = 0; i < 3; i++) (clicked as () => void)();
    await vi.waitFor(() => expect(listener.mock.calls).toEqual([['first'], ['second']]));
  });
});

describe('changes of the plan to shut the PC down', () => {
  it('are reported at each event, without its data', () => {
    const stop = vi.fn();
    vi.mocked(Events.On).mockReturnValue(stop as never);
    const listener = vi.fn();
    expect(new DesktopBackendClient().shutdown.onPlanChanged(listener)).toBe(stop);
    const [name, changed] = vi.mocked(Events.On).mock.calls[0];
    expect(name).toBe('godownloader.shutdown');
    expect(listener).not.toHaveBeenCalled();
    (changed as (event: unknown) => void)({ name, data: null });
    expect(listener.mock.calls).toEqual([[]]);
  });
});

describe('comparing a checksum', () => {
  it('can be stopped', async () => {
    const answer = { algorithm: 'MD5', checksum: '90', matches: true };
    const cancelOn = vi.fn().mockResolvedValueOnce(answer).mockRejectedValueOnce(new Error('[INVALID_REQUEST] no'));
    svc.CompareJobChecksum.mockReturnValue({ cancelOn });
    const { signal } = new AbortController();
    const compare = () => new DesktopBackendClient().jobs.compareJobChecksum('j', '90  a.exe', signal);
    expect(await compare()).toEqual(answer);
    expect(svc.CompareJobChecksum.mock.calls).toEqual([['j', '90  a.exe']]);
    expect(cancelOn.mock.calls).toEqual([[signal]]);
    await expect(compare()).rejects.toMatchObject({ code: 'INVALID_REQUEST', message: 'no' });
  });
});

describe('DesktopBackendClient IPC mapping', () => {
  const client = new DesktopBackendClient();
  const policy = { mode: 'ratio', ratio: 1.5 } as never;

  type Case = { name: string; ipc: string; call: () => Promise<unknown>; args: unknown[] };
  const cases: Case[] = [
    { name: 'browsers.getSettings', ipc: 'GetBrowserSettings', call: () => client.browsers.getSettings(), args: [] },
    { name: 'browsers.setConnected', ipc: 'SetBrowserConnected', call: () => client.browsers.setConnected('edge', true), args: ['edge', true] },
    { name: 'browsers.openExtensionFolder', ipc: 'OpenExtensionFolder', call: () => client.browsers.openExtensionFolder(), args: [] },
    { name: 'desktopPreferences.setKeepAwake', ipc: 'SetKeepAwake', call: () => client.desktopPreferences.setKeepAwake(true), args: [true] },
    { name: 'desktopPreferences.setNotifications', ipc: 'SetNotifications', call: () => client.desktopPreferences.setNotifications(false), args: [false] },
    { name: 'shutdown.getPlan', ipc: 'GetShutdownPlan', call: () => client.shutdown.getPlan(), args: [] },
    { name: 'shutdown.setPlan', ipc: 'SetShutdownPlan', call: () => client.shutdown.setPlan(true), args: [true] },
    { name: 'shutdown.shutDownNow', ipc: 'ShutDownNow', call: () => client.shutdown.shutDownNow(), args: [] },
    { name: 'jobs.pauseJob', ipc: 'PauseJob', call: () => client.jobs.pauseJob('j'), args: ['j'] },
    { name: 'jobs.resumeJob', ipc: 'ResumeJob', call: () => client.jobs.resumeJob('j'), args: ['j'] },
    { name: 'jobs.retryJob', ipc: 'RetryJob', call: () => client.jobs.retryJob('j'), args: ['j'] },
    { name: 'jobs.replaceJobLink', ipc: 'ReplaceJobLink', call: () => client.jobs.replaceJobLink('j', 'https://e/new'), args: ['j', 'https://e/new'] },
    { name: 'jobs.cancelJob', ipc: 'CancelJob', call: () => client.jobs.cancelJob('j'), args: ['j'] },
    { name: 'jobs.deleteJob', ipc: 'DeleteJob', call: () => client.jobs.deleteJob('j', true), args: ['j', true] },
    {
      name: 'jobs.createBatchJobs',
      ipc: 'CreateBatchJobs',
      call: () => client.jobs.createBatchJobs([{ source: 'a' }]),
      args: [JSON.stringify({ inputs: [{ source: 'a' }] })],
    },
    { name: 'jobs.bulkAction', ipc: 'BulkAction', call: () => client.jobs.bulkAction('retry', ['a']), args: ['retry', ['a']] },
    { name: 'jobs.setJobPriority', ipc: 'SetJobPriority', call: () => client.jobs.setJobPriority('j', 'high'), args: ['j', 'high'] },
    { name: 'jobs.selectFormat no subs', ipc: 'SelectFormat', call: () => client.jobs.selectFormat('j', 'f'), args: ['j', 'f', ''] },
    {
      name: 'jobs.selectFormat subs',
      ipc: 'SelectFormat',
      call: () => client.jobs.selectFormat('j', 'f', { languages: ['de'] } as never),
      args: ['j', 'f', JSON.stringify({ languages: ['de'] })],
    },
    {
      name: 'jobs.startTorrent',
      ipc: 'StartTorrent',
      call: () => client.jobs.startTorrent('j', [{ index: 1, selected: false } as never], policy),
      args: ['j', JSON.stringify([{ index: 1, selected: false }]), JSON.stringify(policy)],
    },
    { name: 'jobs.listSharedFolder', ipc: 'ListSharedFolder', call: () => client.jobs.listSharedFolder('f'), args: ['f'] },
    { name: 'jobs.stopSeeding', ipc: 'StopSeeding', call: () => client.jobs.stopSeeding('j'), args: ['j'] },
    { name: 'jobs.getCapabilities', ipc: 'GetCapabilities', call: () => client.jobs.getCapabilities(), args: [] },
    {
      name: 'jobs.resolveCapabilities',
      ipc: 'ResolveCapabilities',
      call: () => client.jobs.resolveCapabilities('magnet:?x', 'aria2'),
      args: [JSON.stringify('magnet:?x'), 'aria2'],
    },
    { name: 'jobs.getJobCapabilities', ipc: 'GetJobCapabilities', call: () => client.jobs.getJobCapabilities('j'), args: ['j'] },
    {
      name: 'jobs.updateJobNetwork',
      ipc: 'UpdateJobNetwork',
      call: () => client.jobs.updateJobNetwork('j', { uploadLimitBytesPerSecond: 9 }),
      args: ['j', JSON.stringify({ uploadLimitBytesPerSecond: 9 })],
    },
    {
      name: 'jobs.addTorrentTrackers',
      ipc: 'AddTorrentTrackers',
      call: () => client.jobs.addTorrentTrackers('j', ['udp://t']),
      args: ['j', ['udp://t']],
    },
    {
      name: 'jobs.updateSeedingPolicy',
      ipc: 'UpdateSeedingPolicy',
      call: () => client.jobs.updateSeedingPolicy('j', policy),
      args: ['j', JSON.stringify(policy)],
    },
    { name: 'jobs.openFolder', ipc: 'OpenFolder', call: () => client.jobs.openFolder(), args: [] },
    { name: 'desktopFiles.showJobFile', ipc: 'ShowJobFile', call: () => client.desktopFiles.showJobFile('j'), args: ['j'] },
    { name: 'jobs.bulkAction delete', ipc: 'BulkAction', call: () => client.jobs.bulkAction('delete', ['a']), args: ['delete', ['a']] },
    { name: 'queue.reorder', ipc: 'ReorderQueue', call: () => client.queue.reorder('low', ['a', 'b']), args: ['low', ['a', 'b']] },
    {
      name: 'categories.createCategory',
      ipc: 'CreateCategory',
      call: () => client.categories.createCategory({ name: 'n', directory: 'd' }),
      args: ['n', 'd'],
    },
    {
      name: 'categories.updateCategory',
      ipc: 'UpdateCategory',
      call: () => client.categories.updateCategory('c', { name: 'n', directory: 'd' }),
      args: ['c', 'n', 'd'],
    },
    { name: 'categories.deleteCategory', ipc: 'DeleteCategory', call: () => client.categories.deleteCategory('c'), args: ['c'] },
    {
      name: 'tracker.createSource',
      ipc: 'CreateTrackerSource',
      call: () => client.tracker.createSource({ name: 'n', url: 'u', enabled: true, refreshIntervalSeconds: 10 } as never),
      args: ['n', 'u', true, 10],
    },
    {
      name: 'tracker.updateSource',
      ipc: 'UpdateTrackerSource',
      call: () => client.tracker.updateSource('s', { name: 'n', url: 'u', enabled: false, refreshIntervalSeconds: 20 }),
      args: ['s', 'n', 'u', false, 20],
    },
    { name: 'tracker.deleteSource', ipc: 'DeleteTrackerSource', call: () => client.tracker.deleteSource('s'), args: ['s'] },
    { name: 'tracker.refreshSource', ipc: 'RefreshTrackerSource', call: () => client.tracker.refreshSource('s'), args: ['s'] },
    { name: 'tracker.refreshAllSources', ipc: 'RefreshAllTrackerSources', call: () => client.tracker.refreshAllSources(), args: [] },
    {
      name: 'mediaAuth.updateSettings',
      ipc: 'UpdateMediaAuthSettings',
      call: () => client.mediaAuth.updateSettings({ browser: 'edge' } as never),
      args: [JSON.stringify({ browser: 'edge' })],
    },
    { name: 'mediaAuth.deleteCookies', ipc: 'DeleteMediaCookies', call: () => client.mediaAuth.deleteCookies(), args: [] },
    { name: 'tools.getYtdlpStatus', ipc: 'GetYtdlpToolStatus', call: () => client.tools.getYtdlpStatus(), args: [] },
    { name: 'tools.getMediaDependencies', ipc: 'GetMediaDependencyStatus', call: () => client.tools.getMediaDependencies(), args: [] },
    { name: 'tools.installYtdlp', ipc: 'InstallYtdlp', call: () => client.tools.installYtdlp(), args: [] },
    { name: 'tools.updateYtdlp', ipc: 'UpdateYtdlp', call: () => client.tools.updateYtdlp(), args: [] },
    { name: 'tools.checkYtdlpUpdate', ipc: 'CheckYtdlpUpdate', call: () => client.tools.checkYtdlpUpdate(), args: [] },
    { name: 'settings.updateSettings', ipc: 'UpdateSettings', call: () => client.settings.updateSettings({ a: 1 } as never), args: [JSON.stringify({ a: 1 })] },
  ];

  it.each(cases)('$name calls $ipc and returns its result', async ({ ipc, call, args }) => {
    const result = { marker: ipc };
    svc[ipc].mockResolvedValue(result);
    const value = await call();
    expect(svc[ipc]).toHaveBeenCalledWith(...args);
    if (value !== undefined) expect(value).toBe(result);
  });

  it.each(cases)('$name wraps a coded IPC failure into ApiResponseError', async ({ ipc, call }) => {
    svc[ipc].mockRejectedValue(new Error('[VALIDATION_ERROR] nope'));
    const err = await call().catch((e) => e);
    expect(err).toBeInstanceOf(ApiResponseError);
    expect(err).toMatchObject({ code: 'VALIDATION_ERROR', message: 'nope' });
  });

  it('createJob forwards every optional argument and default placeholders', async () => {
    svc.CreateJob.mockResolvedValue({ id: 'j' });
    await client.jobs.createJob('https://e/x');
    expect(svc.CreateJob).toHaveBeenLastCalledWith('https://e/x', 'normal', '', '', '', '', '', null, '');
    await client.jobs.createJob('s', 'low', 'c', 'd', 'overwrite', { proxy: 'p' } as never, policy, ['t'], 'aria2');
    expect(svc.CreateJob).toHaveBeenLastCalledWith(
      's', 'low', 'c', 'd', 'overwrite', JSON.stringify({ proxy: 'p' }), JSON.stringify(policy), ['t'], 'aria2',
    );
  });

  it('uploadTorrent base64-encodes the file bytes and fills defaults', async () => {
    svc.UploadTorrent.mockResolvedValue({ id: 't' });
    const bytes = new Uint8Array([0, 1, 254, 255, 65]);
    const file = new File([bytes], 'a.torrent');
    const res = await client.jobs.uploadTorrent(file);
    expect(res).toEqual({ id: 't' });
    expect(svc.UploadTorrent).toHaveBeenLastCalledWith('a.torrent', btoa('\x00\x01\xfe\xffA'), 'normal', '', '', '', '', null);

    await client.jobs.uploadTorrent(file, 'high', 'c', 'd', { proxy: 'p' } as never, policy, ['u']);
    expect(svc.UploadTorrent).toHaveBeenLastCalledWith(
      'a.torrent', btoa('\x00\x01\xfe\xffA'), 'high', 'c', 'd', JSON.stringify({ proxy: 'p' }), JSON.stringify(policy), ['u'],
    );
  });

  it('importCookies sends the file text content', async () => {
    svc.ImportMediaCookies.mockResolvedValue({ hasCookies: true });
    const res = await client.mediaAuth.importCookies(new File(['# Netscape HTTP Cookie File'], 'c.txt'));
    expect(res).toEqual({ hasCookies: true });
    expect(svc.ImportMediaCookies).toHaveBeenCalledWith('# Netscape HTTP Cookie File');
  });

  it('list reads default to an empty array when the IPC returns null', async () => {
    svc.GetJobs.mockResolvedValue(null);
    svc.GetTorrentFiles.mockResolvedValue(null);
    svc.GetCategories.mockResolvedValue(null);
    svc.GetTrackerSources.mockResolvedValue(null);
    await expect(client.jobs.getJobs()).resolves.toEqual([]);
    await expect(client.jobs.getTorrentFiles('j')).resolves.toEqual([]);
    await expect(client.categories.getCategories()).resolves.toEqual([]);
    await expect(client.tracker.getSources()).resolves.toEqual([]);
  });

  it('list reads return the IPC payload when present', async () => {
    svc.GetTorrentFiles.mockResolvedValue([{ index: 0 }]);
    svc.GetTrackerSources.mockResolvedValue([{ id: 's' }]);
    await expect(client.jobs.getTorrentFiles('j')).resolves.toEqual([{ index: 0 }]);
    await expect(client.tracker.getSources()).resolves.toEqual([{ id: 's' }]);
  });

  it('getJob throws JOB_NOT_FOUND on a null response and returns the job otherwise', async () => {
    svc.GetJob.mockResolvedValueOnce(null);
    await expect(client.jobs.getJob('x')).rejects.toMatchObject({ code: 'JOB_NOT_FOUND' });
    svc.GetJob.mockResolvedValueOnce({ id: 'x' });
    await expect(client.jobs.getJob('x')).resolves.toEqual({ id: 'x' });
  });

  it('getRecoverySummary substitutes an empty summary for a null response', async () => {
    svc.GetRecoverySummary.mockResolvedValue(null);
    await expect(client.jobs.getRecoverySummary()).resolves.toEqual({
      reconciledFinalizations: 0,
      reattachedTransfers: 0,
      restartedMetadataAcquisitions: 0,
      interruptedMediaJobs: 0,
      issues: [],
    });
  });

  it('sync.subscribeEvents returns a DesktopEventSubscription bound to Wails events', async () => {
    const unlisten = vi.fn();
    vi.mocked(Events.On).mockReturnValue(unlisten as never);
    const onConnected = vi.fn();
    const sub = client.sync.subscribeEvents({ onEvent: vi.fn(), onConnected });
    expect(sub).toBeInstanceOf(DesktopEventSubscription);
    expect(Events.On).toHaveBeenCalledWith('godownloader.event', expect.any(Function));
    expect(onConnected).toHaveBeenCalledTimes(1);
    sub.close();
    expect(unlisten).toHaveBeenCalledTimes(1);
  });

  it('getVersion surfaces wrapped errors', async () => {
    svc.GetAppVersion.mockRejectedValue('plain failure');
    await expect(client.appInfo.getVersion()).rejects.toMatchObject({ code: 'INTERNAL_ERROR', message: 'plain failure' });
  });
});

describe('DesktopEventSubscription edge cases', () => {
  function captureListener() {
    let cb: ((ev: any) => void) | null = null;
    const unlisten = vi.fn();
    vi.mocked(Events.On).mockImplementation((_n: any, fn: any) => {
      cb = fn;
      return unlisten;
    });
    return { emit: (ev: any) => cb!(ev), unlisten };
  }

  function deferred<T>() {
    let resolve!: (v: T) => void;
    let reject!: (e: unknown) => void;
    const promise = new Promise<T>((res, rej) => {
      resolve = res;
      reject = rej;
    });
    return { promise, resolve, reject };
  }

  it('reports Events.On failures through onError and still resolves ready', async () => {
    vi.mocked(Events.On).mockImplementation(() => {
      throw new Error('runtime missing');
    });
    const onError = vi.fn();
    const sub = new DesktopEventSubscription({ onEvent: vi.fn(), onError });
    await sub.ready;
    expect(onError).toHaveBeenCalledWith(expect.objectContaining({ message: 'runtime missing' }));
    expect(() => sub.close()).not.toThrow();
  });

  it('survives an Events.On failure without an onError handler', async () => {
    vi.mocked(Events.On).mockImplementation(() => {
      throw new Error('x');
    });
    const sub = new DesktopEventSubscription({ onEvent: vi.fn() });
    await expect(sub.ready).resolves.toBeUndefined();
  });

  it('ignores empty payloads, drops duplicates, and routes listener exceptions to onError', async () => {
    const { emit } = captureListener();
    const onEvent = vi.fn((type: string) => {
      if (type === 'boom') throw new Error('handler exploded');
    });
    const onError = vi.fn();
    const sub = new DesktopEventSubscription({ onEvent, onError });
    await sub.ready;
    expect(svc.RecordStateSyncCompleted).toHaveBeenCalledWith(0);

    emit(undefined);
    emit({});
    emit({ data: { type: 'job.updated', sequence: 1, job: { id: 'a' } } });
    emit({ data: { type: 'job.updated', sequence: 1, job: { id: 'a' } } });
    emit({ data: { type: 'job.updated', sequence: 2 } });
    emit({ data: { type: 'boom' } });

    expect(onEvent.mock.calls.slice(0, 2)).toEqual([
      ['job.updated', { id: 'a' }, 1],
      ['job.updated', {}, 2],
    ]);
    expect(onError).toHaveBeenCalledWith(expect.objectContaining({ message: 'handler exploded' }));

    sub.close();
    emit({ data: { type: 'job.updated', sequence: 3 } });
    expect(onEvent).toHaveBeenCalledTimes(3);
  });

  it('live sync.required without data falls back to an event_gap payload', async () => {
    const { emit } = captureListener();
    const onSyncRequired = vi.fn();
    const sub = new DesktopEventSubscription({ onEvent: vi.fn(), onSyncRequired });
    await sub.ready;
    emit({ data: { type: 'sync.required' } });
    expect(onSyncRequired).toHaveBeenCalledWith({ cursor: 0, reason: 'event_gap' });
  });

  it('diagnostic.ping with a non-string token records an empty token and is still delivered', async () => {
    const { emit } = captureListener();
    const onEvent = vi.fn();
    const sub = new DesktopEventSubscription({ onEvent });
    await sub.ready;
    emit({ data: { type: 'diagnostic.ping', data: { not: 'string' } } });
    expect(svc.RecordDiagnosticDelivery).toHaveBeenCalledWith('');
    expect(onEvent).toHaveBeenCalledWith('diagnostic.ping', {}, undefined);
  });

  it('replays events with missing jobs and non-numeric sequences without moving the cursor', async () => {
    captureListener();
    svc.GetEventsAfter.mockResolvedValue({
      events: [
        { type: 'job.updated', sequence: 'x' },
        { type: 'job.updated', sequence: 11, job: { id: 'b' } },
      ],
    });
    const onEvent = vi.fn();
    const sub = new DesktopEventSubscription({ onEvent, getCursor: () => 10 });
    await sub.ready;
    expect(svc.GetEventsAfter).toHaveBeenCalledWith(10);
    expect(onEvent.mock.calls).toEqual([
      ['job.updated', {}, 'x'],
      ['job.updated', { id: 'b' }, 11],
    ]);
    expect(svc.RecordStateSyncCompleted).toHaveBeenCalledWith(11);
  });

  it('handles a replay response without an events array', async () => {
    captureListener();
    svc.GetEventsAfter.mockResolvedValue({});
    const onEvent = vi.fn();
    const sub = new DesktopEventSubscription({ onEvent, getCursor: () => 4 });
    await sub.ready;
    expect(onEvent).not.toHaveBeenCalled();
    expect(svc.RecordStateSyncCompleted).toHaveBeenCalledWith(4);
  });

  it('reports a failed replay through onError and then processes live events', async () => {
    const { emit } = captureListener();
    svc.GetEventsAfter.mockRejectedValue(new Error('ipc down'));
    const onEvent = vi.fn();
    const onError = vi.fn();
    const sub = new DesktopEventSubscription({ onEvent, onError, getCursor: () => 3 });
    await sub.ready;
    expect(onError).toHaveBeenCalledWith(expect.objectContaining({ message: 'ipc down' }));
    emit({ data: { type: 'job.updated', sequence: 4 } });
    expect(onEvent).toHaveBeenCalledWith('job.updated', {}, 4);
  });

  it('stays silent when closed before a failed replay settles', async () => {
    captureListener();
    const d = deferred<unknown>();
    svc.GetEventsAfter.mockReturnValue(d.promise);
    const onError = vi.fn();
    const sub = new DesktopEventSubscription({ onEvent: vi.fn(), onError, getCursor: () => 3 });
    sub.close();
    d.reject(new Error('late'));
    await sub.ready;
    expect(onError).not.toHaveBeenCalled();
  });

  it('dispatches nothing when closed before a successful replay settles', async () => {
    const { emit, unlisten } = captureListener();
    const d = deferred<unknown>();
    svc.GetEventsAfter.mockReturnValue(d.promise);
    const onEvent = vi.fn();
    const sub = new DesktopEventSubscription({ onEvent, getCursor: () => 3 });
    emit({ data: { type: 'job.updated', sequence: 5 } });
    sub.close();
    expect(unlisten).toHaveBeenCalledTimes(1);
    d.resolve({ events: [{ type: 'job.updated', sequence: 4 }] });
    await sub.ready;
    expect(onEvent).not.toHaveBeenCalled();
  });

  it('stops replay and drain loops when the consumer closes mid-dispatch', async () => {
    const { emit } = captureListener();
    const d = deferred<unknown>();
    svc.GetEventsAfter.mockReturnValue(d.promise);
    let sub!: DesktopEventSubscription;
    const onEvent = vi.fn(() => sub.close());
    sub = new DesktopEventSubscription({ onEvent, getCursor: () => 1 });
    emit({ data: { type: 'job.updated', sequence: 4 } });
    d.resolve({ events: [{ type: 'job.updated', sequence: 2 }, { type: 'job.updated', sequence: 3 }] });
    await sub.ready;
    expect(onEvent).toHaveBeenCalledTimes(1);
    expect(onEvent).toHaveBeenCalledWith('job.updated', {}, 2);

    // Close during the queued-live drain.
    const second = captureListener();
    const d2 = deferred<unknown>();
    svc.GetEventsAfter.mockReturnValue(d2.promise);
    let sub2!: DesktopEventSubscription;
    const onEvent2 = vi.fn(() => sub2.close());
    sub2 = new DesktopEventSubscription({ onEvent: onEvent2, getCursor: () => 1 });
    second.emit({ data: { type: 'job.updated', sequence: 2 } });
    second.emit({ data: { type: 'job.updated', sequence: 3 } });
    d2.resolve({ events: [] });
    await sub2.ready;
    expect(onEvent2).toHaveBeenCalledTimes(1);
    expect(onEvent2).toHaveBeenCalledWith('job.updated', {}, 2);
  });

  it('tolerates a gap response without an onSyncRequired handler and clears queued events', async () => {
    const { emit } = captureListener();
    const d = deferred<unknown>();
    svc.GetEventsAfter.mockReturnValue(d.promise);
    const onEvent = vi.fn();
    const sub = new DesktopEventSubscription({ onEvent, getCursor: () => 2 });
    emit({ data: { type: 'job.updated', sequence: 9 } });
    d.resolve({ gapDetected: true });
    await sub.ready;
    expect(onEvent).not.toHaveBeenCalled();
  });
});

describe('desktop folders and messages', () => {
  const client = new DesktopBackendClient();

  it('returns the chosen folder, and null when the user cancels', async () => {
    svc.PickFolder.mockResolvedValueOnce('D:\\Films');
    expect(await client.desktopFiles.pickFolder('C:\\Downloads')).toBe('D:\\Films');
    expect(svc.PickFolder).toHaveBeenCalledWith('C:\\Downloads');
    svc.PickFolder.mockResolvedValueOnce('');
    expect(await client.desktopFiles.pickFolder('')).toBeNull();
  });

  it('never shows the code in front of a message with several lines', () => {
    expect(() => wrapIpcError(new Error('[INVALID_REQUEST] The folder is not usable.\nChoose another one.'))).toThrowError(
      expect.objectContaining({ code: 'INVALID_REQUEST', message: 'The folder is not usable.\nChoose another one.' }),
    );
  });

  it('reports the connection only after the missed events were read', async () => {
    vi.mocked(Events.On).mockReturnValue(vi.fn());
    svc.GetEventsAfter.mockRejectedValueOnce(new Error('unavailable'));
    const failed = { onConnected: vi.fn(), onError: vi.fn() };
    await new DesktopEventSubscription({ onEvent: vi.fn(), getCursor: () => 3, ...failed }).ready;
    expect(failed.onConnected).not.toHaveBeenCalled();
    expect(failed.onError).toHaveBeenCalledTimes(1);

    svc.GetEventsAfter.mockResolvedValueOnce({ events: [] });
    const connected = vi.fn();
    await new DesktopEventSubscription({ onEvent: vi.fn(), getCursor: () => 3, onConnected: connected }).ready;
    expect(connected).toHaveBeenCalledTimes(1);
  });
});
