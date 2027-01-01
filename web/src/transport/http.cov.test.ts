import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import {
  HttpBackendClient,
  HttpEventSubscription,
  authFetch,
  connectSSE,
  getCsrfToken,
  initSession,
  setCsrfToken,
} from './http';
import { ApiResponseError } from './types';

type FetchCall = { url: string; method: string; body: unknown; headers: Headers };

function jsonResponse(body: unknown, status = 200, statusText = ''): Response {
  return new Response(JSON.stringify(body), {
    status,
    statusText,
    headers: { 'Content-Type': 'application/json' },
  });
}

/** Installs a fetch mock that answers every call with `responder` and records the decoded request. */
function mockFetch(responder: (url: string, init?: RequestInit) => Response = () => jsonResponse({ ok: true })) {
  const calls: FetchCall[] = [];
  const spy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
    const url = String(input);
    let body: unknown = init?.body;
    if (typeof body === 'string') body = JSON.parse(body);
    calls.push({
      url,
      method: (init?.method || 'GET').toUpperCase(),
      body,
      headers: new Headers(init?.headers),
    });
    return responder(url, init);
  });
  return { spy, calls };
}

function clearCsrfCookie() {
  document.cookie = 'godownloader_csrf=; expires=Thu, 01 Jan 1970 00:00:00 GMT; path=/';
}

beforeEach(() => {
  vi.restoreAllMocks();
  setCsrfToken(null);
  clearCsrfCookie();
});

afterEach(() => {
  vi.restoreAllMocks();
  clearCsrfCookie();
});

describe('HTTP CSRF/session helpers', () => {
  it('reads the CSRF token from the cookie when nothing is cached and decodes it', () => {
    expect(getCsrfToken()).toBeNull();
    document.cookie = 'other=1; path=/';
    document.cookie = `godownloader_csrf=${encodeURIComponent('a b/c')}; path=/`;
    expect(getCsrfToken()).toBe('a b/c');
    setCsrfToken('cached');
    expect(getCsrfToken()).toBe('cached');
  });

  it('returns null when cookies exist but none is the CSRF cookie', () => {
    document.cookie = 'unrelated=1; path=/';
    expect(getCsrfToken()).toBeNull();
  });

  it('initSession falls back to the cookie token when the session endpoint fails', async () => {
    document.cookie = 'godownloader_csrf=cookie-token; path=/';
    mockFetch(() => jsonResponse({}, 500));
    await expect(initSession()).resolves.toEqual({ csrfToken: 'cookie-token' });
  });

  it('initSession swallows network errors and returns an empty token', async () => {
    vi.spyOn(globalThis, 'fetch').mockRejectedValue(new TypeError('offline'));
    await expect(initSession()).resolves.toEqual({ csrfToken: '' });
  });

  it('initSession returns the body without caching when no token is present', async () => {
    mockFetch(() => jsonResponse({ status: 'ok' }));
    await expect(initSession()).resolves.toEqual({ status: 'ok' });
    expect(getCsrfToken()).toBeNull();
  });

  it('authFetch keeps an explicit X-CSRF-Token and does not add one to GET requests', async () => {
    setCsrfToken('cached');
    const { calls } = mockFetch();
    await authFetch('/api/v1/x', { method: 'post', headers: { 'X-CSRF-Token': 'explicit' } });
    await authFetch('/api/v1/y');
    expect(calls[0].headers.get('X-CSRF-Token')).toBe('explicit');
    expect(calls[1].headers.has('X-CSRF-Token')).toBe(false);
  });

  it('authFetch retries a 401 GET once without adding a CSRF header', async () => {
    let n = 0;
    const { calls } = mockFetch((url) => {
      n++;
      if (url.endsWith('/auth/session')) return jsonResponse({ csrfToken: 'fresh' });
      return n === 1 ? jsonResponse({}, 401) : jsonResponse(['ok']);
    });
    const res = await authFetch('/api/v1/jobs');
    expect(res.status).toBe(200);
    expect(calls.map((c) => c.url)).toEqual(['/api/v1/jobs', '/api/v1/auth/session', '/api/v1/jobs']);
    expect(calls[2].headers.has('X-CSRF-Token')).toBe(false);
  });

  it('authFetch returns the 401 when re-bootstrap yields no token, and never retries twice', async () => {
    const { calls } = mockFetch((url) =>
      url.endsWith('/auth/session') ? jsonResponse({}, 500) : jsonResponse({}, 401),
    );
    const res = await authFetch('/api/v1/jobs', { method: 'DELETE' });
    expect(res.status).toBe(401);
    expect(calls).toHaveLength(2);

    calls.length = 0;
    const second = await authFetch('/api/v1/jobs', undefined, true);
    expect(second.status).toBe(401);
    expect(calls).toHaveLength(1);
  });

  it('authFetch does not re-bootstrap a 401 from the session endpoint itself', async () => {
    const { calls } = mockFetch(() => jsonResponse({}, 401));
    const res = await authFetch('/api/v1/auth/session');
    expect(res.status).toBe(401);
    expect(calls).toHaveLength(1);
  });
});

describe('HttpBackendClient request mapping', () => {
  const file = new File(['d8:announce'], 'x.torrent');
  const client = new HttpBackendClient();
  const policy = { mode: 'ratio', ratio: 2 } as never;

  type Case = {
    name: string;
    call: () => Promise<unknown>;
    url: string;
    method: string;
    body?: unknown;
  };

  const cases: Case[] = [
    { name: 'jobs.getJobs', call: () => client.jobs.getJobs(), url: '/api/v1/jobs', method: 'GET' },
    { name: 'jobs.getJob', call: () => client.jobs.getJob('j1'), url: '/api/v1/jobs/j1', method: 'GET' },
    {
      name: 'jobs.createJob',
      call: () => client.jobs.createJob('https://e/x', 'high', 'c1', 'D:/x', 'rename', undefined, undefined, ['udp://t'], 'aria2'),
      url: '/api/v1/jobs',
      method: 'POST',
      body: { source: 'https://e/x', priority: 'high', categoryId: 'c1', destinationDir: 'D:/x', conflictPolicy: 'rename', trackers: ['udp://t'], engine: 'aria2' },
    },
    {
      name: 'jobs.createJob default priority',
      call: () => client.jobs.createJob('https://e/y'),
      url: '/api/v1/jobs',
      method: 'POST',
      body: { source: 'https://e/y', priority: 'normal' },
    },
    {
      name: 'jobs.createBatchJobs',
      call: () => client.jobs.createBatchJobs([{ source: 'a' }, { source: 'b', priority: 'low' }]),
      url: '/api/v1/jobs/batch',
      method: 'POST',
      body: { inputs: [{ source: 'a' }, { source: 'b', priority: 'low' }] },
    },
    { name: 'jobs.pauseJob', call: () => client.jobs.pauseJob('j1'), url: '/api/v1/jobs/j1/pause', method: 'POST' },
    { name: 'jobs.resumeJob', call: () => client.jobs.resumeJob('j1'), url: '/api/v1/jobs/j1/resume', method: 'POST' },
    { name: 'jobs.retryJob', call: () => client.jobs.retryJob('j1'), url: '/api/v1/jobs/j1/retry', method: 'POST' },
    {
      name: 'jobs.replaceJobLink',
      call: () => client.jobs.replaceJobLink('j1', 'https://e/new?a=1&b=2'),
      url: '/api/v1/jobs/j1/link',
      method: 'PUT',
      body: { source: 'https://e/new?a=1&b=2' },
    },
    {
      name: 'jobs.compareJobChecksum',
      call: () => client.jobs.compareJobChecksum('j1', 'ba78  a.exe\n', new AbortController().signal),
      url: '/api/v1/jobs/j1/checksum',
      method: 'POST',
      body: { checksum: 'ba78  a.exe\n' },
    },
    { name: 'jobs.cancelJob', call: () => client.jobs.cancelJob('j1'), url: '/api/v1/jobs/j1/cancel', method: 'POST' },
    {
      name: 'jobs.deleteJob encodes the id',
      call: () => client.jobs.deleteJob('a/b', true),
      url: '/api/v1/jobs/a%2Fb',
      method: 'DELETE',
      body: { deleteFiles: true },
    },
    {
      name: 'jobs.bulkAction',
      call: () => client.jobs.bulkAction('pause', ['a', 'b']),
      url: '/api/v1/jobs/bulk',
      method: 'POST',
      body: { action: 'pause', jobIds: ['a', 'b'] },
    },
    {
      name: 'jobs.setJobPriority',
      call: () => client.jobs.setJobPriority('j1', 'low'),
      url: '/api/v1/jobs/j1/priority',
      method: 'PUT',
      body: { priority: 'low' },
    },
    {
      name: 'jobs.selectFormat without subtitles',
      call: () => client.jobs.selectFormat('j1', 'f22'),
      url: '/api/v1/jobs/j1/format',
      method: 'POST',
      body: { formatId: 'f22' },
    },
    {
      name: 'jobs.selectFormat with subtitles',
      call: () => client.jobs.selectFormat('j1', 'f22', { languages: ['en'] } as never),
      url: '/api/v1/jobs/j1/format',
      method: 'POST',
      body: { formatId: 'f22', subtitleOptions: { languages: ['en'] } },
    },
    { name: 'jobs.getTorrentFiles', call: () => client.jobs.getTorrentFiles('j1'), url: '/api/v1/jobs/j1/torrent/files', method: 'GET' },
    {
      name: 'jobs.startTorrent',
      call: () => client.jobs.startTorrent('j1', [{ index: 0, selected: true } as never], policy),
      url: '/api/v1/jobs/j1/torrent/start',
      method: 'POST',
      body: { files: [{ index: 0, selected: true }], seedingPolicy: { mode: 'ratio', ratio: 2 } },
    },
    { name: 'jobs.stopSeeding', call: () => client.jobs.stopSeeding('j1'), url: '/api/v1/jobs/j1/stop-seeding', method: 'POST' },
    {
      name: 'jobs.listSharedFolder',
      call: () => client.jobs.listSharedFolder('f'),
      url: '/api/v1/folders/list',
      method: 'POST',
      body: { source: 'f' },
    },
    { name: 'jobs.getCapabilities', call: () => client.jobs.getCapabilities(), url: '/api/v1/capabilities', method: 'GET' },
    {
      name: 'jobs.resolveCapabilities',
      call: () => client.jobs.resolveCapabilities(['a', 'b'], 'aria2'),
      url: '/api/v1/capabilities/resolve',
      method: 'POST',
      body: { source: ['a', 'b'], engine: 'aria2' },
    },
    { name: 'jobs.getJobCapabilities', call: () => client.jobs.getJobCapabilities('j1'), url: '/api/v1/jobs/j1/capabilities', method: 'GET' },
    {
      name: 'jobs.updateJobNetwork',
      call: () => client.jobs.updateJobNetwork('j1', { downloadLimitBytesPerSecond: 5 }),
      url: '/api/v1/jobs/j1/network',
      method: 'PUT',
      body: { downloadLimitBytesPerSecond: 5 },
    },
    {
      name: 'jobs.addTorrentTrackers',
      call: () => client.jobs.addTorrentTrackers('j1', ['udp://t']),
      url: '/api/v1/jobs/j1/torrent/trackers',
      method: 'POST',
      body: { trackers: ['udp://t'] },
    },
    {
      name: 'jobs.updateSeedingPolicy',
      call: () => client.jobs.updateSeedingPolicy('j1', policy),
      url: '/api/v1/jobs/j1/torrent/seeding-policy',
      method: 'PUT',
      body: { mode: 'ratio', ratio: 2 },
    },
    { name: 'jobs.openFolder', call: () => client.jobs.openFolder(), url: '/api/v1/open-folder', method: 'POST' },
    { name: 'jobs.getRecoverySummary', call: () => client.jobs.getRecoverySummary(), url: '/api/v1/jobs/recovery-summary', method: 'GET' },
    { name: 'queue.getSnapshot', call: () => client.queue.getSnapshot(), url: '/api/v1/queue', method: 'GET' },
    {
      name: 'queue.reorder',
      call: () => client.queue.reorder('high', ['a']),
      url: '/api/v1/queue/reorder',
      method: 'PUT',
      body: { priority: 'high', jobIds: ['a'] },
    },
    { name: 'settings.getSettings', call: () => client.settings.getSettings(), url: '/api/v1/settings', method: 'GET' },
    {
      name: 'settings.updateSettings',
      call: () => client.settings.updateSettings({ maxConcurrentDownloads: 4 } as never),
      url: '/api/v1/settings',
      method: 'PUT',
      body: { maxConcurrentDownloads: 4 },
    },
    { name: 'categories.getCategories', call: () => client.categories.getCategories(), url: '/api/v1/categories', method: 'GET' },
    {
      name: 'categories.createCategory',
      call: () => client.categories.createCategory({ name: 'n', directory: 'd' }),
      url: '/api/v1/categories',
      method: 'POST',
      body: { name: 'n', directory: 'd' },
    },
    {
      name: 'categories.updateCategory',
      call: () => client.categories.updateCategory('c1', { name: 'n2', directory: 'd2' }),
      url: '/api/v1/categories/c1',
      method: 'PUT',
      body: { name: 'n2', directory: 'd2' },
    },
    { name: 'categories.deleteCategory', call: () => client.categories.deleteCategory('c1'), url: '/api/v1/categories/c1', method: 'DELETE' },
    { name: 'tracker.getSources', call: () => client.tracker.getSources(), url: '/api/v1/tracker-sources', method: 'GET' },
    {
      name: 'tracker.createSource',
      call: () => client.tracker.createSource({ name: 'n', url: 'https://t', enabled: true, refreshIntervalSeconds: 60 } as never),
      url: '/api/v1/tracker-sources',
      method: 'POST',
      body: { name: 'n', url: 'https://t', enabled: true, refreshIntervalSeconds: 60 },
    },
    {
      name: 'tracker.updateSource',
      call: () => client.tracker.updateSource('s1', { name: 'n', url: 'https://t', enabled: false, refreshIntervalSeconds: 30 }),
      url: '/api/v1/tracker-sources/s1',
      method: 'PUT',
      body: { name: 'n', url: 'https://t', enabled: false, refreshIntervalSeconds: 30 },
    },
    { name: 'tracker.deleteSource', call: () => client.tracker.deleteSource('s1'), url: '/api/v1/tracker-sources/s1', method: 'DELETE' },
    { name: 'tracker.refreshSource', call: () => client.tracker.refreshSource('s1'), url: '/api/v1/tracker-sources/s1/refresh', method: 'POST' },
    { name: 'tracker.refreshAllSources', call: () => client.tracker.refreshAllSources(), url: '/api/v1/tracker-sources/refresh', method: 'POST' },
    { name: 'mediaAuth.getSettings', call: () => client.mediaAuth.getSettings(), url: '/api/v1/media-auth', method: 'GET' },
    {
      name: 'mediaAuth.updateSettings',
      call: () => client.mediaAuth.updateSettings({ browser: 'firefox' } as never),
      url: '/api/v1/media-auth',
      method: 'PUT',
      body: { browser: 'firefox' },
    },
    { name: 'mediaAuth.deleteCookies', call: () => client.mediaAuth.deleteCookies(), url: '/api/v1/media-auth/cookies', method: 'DELETE' },
    { name: 'tools.getYtdlpStatus', call: () => client.tools!.getYtdlpStatus(), url: '/api/v1/tools/yt-dlp', method: 'GET' },
    { name: 'tools.getMediaDependencies', call: () => client.tools!.getMediaDependencies(), url: '/api/v1/tools/media-dependencies', method: 'GET' },
    { name: 'tools.installYtdlp', call: () => client.tools!.installYtdlp(), url: '/api/v1/tools/yt-dlp/install', method: 'POST' },
    { name: 'tools.updateYtdlp', call: () => client.tools!.updateYtdlp(), url: '/api/v1/tools/yt-dlp/update', method: 'POST' },
    { name: 'tools.checkYtdlpUpdate', call: () => client.tools!.checkYtdlpUpdate(), url: '/api/v1/tools/yt-dlp/check-update', method: 'POST' },
    { name: 'sync.getSnapshot', call: () => client.sync.getSnapshot(), url: '/api/v1/sync/snapshot', method: 'GET' },
  ];

  it.each(cases)('$name -> $method $url', async ({ call, url, method, body }) => {
    const { calls } = mockFetch(() => jsonResponse({ echoed: true }));
    await call();
    expect(calls).toHaveLength(1);
    expect(calls[0].url).toBe(url);
    expect(calls[0].method).toBe(method);
    if (body !== undefined) {
      expect(calls[0].body).toEqual(body);
    }
  });

  it('returns the decoded JSON body to the caller', async () => {
    mockFetch(() => jsonResponse([{ id: 'j1' }]));
    await expect(client.jobs.getJobs()).resolves.toEqual([{ id: 'j1' }]);
  });

  it('uploadTorrent sends only provided multipart fields', async () => {
    const { spy } = mockFetch(() => jsonResponse({ id: 't1' }));
    await client.jobs.uploadTorrent(
      file,
      'high',
      'c1',
      'D:/t',
      { downloadLimitBytesPerSecond: 1 } as never,
      policy,
      ['udp://a'],
    );
    let form = spy.mock.calls[0][1]!.body as FormData;
    expect(spy.mock.calls[0][0]).toBe('/api/v1/jobs/torrent');
    expect((form.get('torrent') as File).name).toBe('x.torrent');
    expect(form.get('priority')).toBe('high');
    expect(form.get('categoryId')).toBe('c1');
    expect(form.get('destinationDir')).toBe('D:/t');
    expect(JSON.parse(form.get('networkPolicy') as string)).toEqual({ downloadLimitBytesPerSecond: 1 });
    expect(JSON.parse(form.get('seedingPolicy') as string)).toEqual({ mode: 'ratio', ratio: 2 });
    expect(JSON.parse(form.get('trackers') as string)).toEqual(['udp://a']);

    await client.jobs.uploadTorrent(file, undefined, undefined, undefined, undefined, undefined, []);
    form = spy.mock.calls[1][1]!.body as FormData;
    expect([...form.keys()]).toEqual(['torrent']);
  });

  it('importCookies posts the cookie file as multipart "file"', async () => {
    const { spy } = mockFetch(() => jsonResponse({ hasCookies: true }));
    const res = await client.mediaAuth.importCookies(new File(['# Netscape'], 'cookies.txt'));
    expect(res).toEqual({ hasCookies: true });
    expect(spy.mock.calls[0][0]).toBe('/api/v1/media-auth/cookies');
    const form = spy.mock.calls[0][1]!.body as FormData;
    expect((form.get('file') as File).name).toBe('cookies.txt');
  });
});

describe('HTTP error handling', () => {
  const client = new HttpBackendClient();

  it('maps a structured error body to ApiResponseError with code and message', async () => {
    mockFetch(() => jsonResponse({ error: { code: 'JOB_NOT_FOUND', message: 'no such job' } }, 404));
    const err = await client.jobs.getJob('x').catch((e) => e);
    expect(err).toBeInstanceOf(ApiResponseError);
    expect(err.code).toBe('JOB_NOT_FOUND');
    expect(err.message).toBe('no such job');
  });

  it('uses UNKNOWN and a status message when the error body is not JSON', async () => {
    mockFetch(() => new Response('boom', { status: 502 }));
    const err = await client.queue.getSnapshot().catch((e) => e);
    expect(err).toBeInstanceOf(ApiResponseError);
    expect(err.code).toBe('UNKNOWN');
    expect(err.message).toBe('Request failed with status 502');
  });

  it('deleteJob surfaces the server message, or the status text when the body is unreadable', async () => {
    mockFetch(() => jsonResponse({ error: { message: 'locked' } }, 409));
    await expect(client.jobs.deleteJob('j1', false)).rejects.toThrow('locked');

    vi.restoreAllMocks();
    mockFetch(() => new Response('nope', { status: 500, statusText: 'Internal Server Error' }));
    await expect(client.jobs.deleteJob('j1', false)).rejects.toThrow('Failed to delete job: Internal Server Error');
  });

  it('deleteJob resolves without reading the body on success', async () => {
    mockFetch(() => new Response(null, { status: 204 }));
    await expect(client.jobs.deleteJob('j1', false)).resolves.toBeUndefined();
  });

  it('tracker.deleteSource resolves on 204 and throws a typed error otherwise', async () => {
    mockFetch(() => new Response(null, { status: 204 }));
    await expect(client.tracker.deleteSource('s1')).resolves.toBeUndefined();

    vi.restoreAllMocks();
    mockFetch(() => jsonResponse({ error: { code: 'SOURCE_NOT_FOUND', message: 'gone' } }, 404));
    await expect(client.tracker.deleteSource('s1')).rejects.toMatchObject({ code: 'SOURCE_NOT_FOUND', message: 'gone' });
  });

  it('reorder and deleteCategory reject on error responses', async () => {
    mockFetch(() => jsonResponse({ error: { code: 'VALIDATION_ERROR', message: 'bad' } }, 400));
    await expect(client.queue.reorder('low', [])).rejects.toMatchObject({ code: 'VALIDATION_ERROR' });
    await expect(client.categories.deleteCategory('c')).rejects.toMatchObject({ code: 'VALIDATION_ERROR' });
  });
});

class FakeEventSource {
  static instances: FakeEventSource[] = [];
  url: string;
  closed = false;
  throwOnClose = false;
  onerror: (() => void) | null = null;
  listeners = new Map<string, Set<(e: any) => void>>();
  constructor(url: string) {
    this.url = url;
    FakeEventSource.instances.push(this);
  }
  addEventListener(type: string, fn: (e: any) => void) {
    if (!this.listeners.has(type)) this.listeners.set(type, new Set());
    this.listeners.get(type)!.add(fn);
  }
  removeEventListener(type: string, fn: (e: any) => void) {
    this.listeners.get(type)?.delete(fn);
  }
  emit(type: string, data?: string, lastEventId = '') {
    for (const fn of [...(this.listeners.get(type) ?? [])]) fn({ type, data, lastEventId });
  }
  count(type: string) {
    return this.listeners.get(type)?.size ?? 0;
  }
  close() {
    this.closed = true;
    if (this.throwOnClose) throw new Error('close failed');
  }
}

describe('connectSSE and HttpEventSubscription', () => {
  const original = globalThis.EventSource;
  beforeEach(() => {
    FakeEventSource.instances = [];
    globalThis.EventSource = FakeEventSource as any;
  });
  afterEach(() => {
    globalThis.EventSource = original;
  });

  it.each([
    { cursor: undefined, url: '/api/v1/events' },
    { cursor: -1, url: '/api/v1/events' },
    { cursor: 0, url: '/api/v1/events?cursor=0' },
    { cursor: 17, url: '/api/v1/events?cursor=17' },
  ])('builds the stream URL for cursor $cursor', ({ cursor, url }) => {
    const es = connectSSE(() => {}, undefined, () => cursor) as unknown as FakeEventSource;
    expect(es.url).toBe(url);
  });

  it('dispatches job events with parsed sequence and ignores malformed payloads', () => {
    const onEvent = vi.fn();
    const es = connectSSE(onEvent) as unknown as FakeEventSource;
    expect(es.url).toBe('/api/v1/events');
    for (const t of ['job.created', 'job.updated', 'job.completed', 'job.failed', 'job.cancelled', 'job.deleted']) {
      expect(es.count(t)).toBe(1);
    }
    expect(es.count('sync.required')).toBe(0);

    es.emit('job.updated', JSON.stringify({ id: 'a' }), '12');
    es.emit('job.created', JSON.stringify({ id: 'b' }), '');
    es.emit('job.failed', JSON.stringify({ id: 'c' }), 'not-a-number');
    es.emit('job.completed', '{bad json', '3');

    expect(onEvent.mock.calls).toEqual([
      ['job.updated', { id: 'a' }, 12],
      ['job.created', { id: 'b' }, undefined],
      ['job.failed', { id: 'c' }, undefined],
    ]);
    expect(typeof (es as any).onerror).toBe('function');
    expect(() => (es as any).onerror()).not.toThrow();
  });

  it('sync.required closes the stream and forwards the payload or a fallback', () => {
    const onSync = vi.fn();
    const es = connectSSE(() => {}, onSync) as unknown as FakeEventSource;
    es.emit('sync.required', JSON.stringify({ cursor: 9, reason: 'event_gap' }));
    expect(es.closed).toBe(true);
    expect(onSync).toHaveBeenLastCalledWith({ cursor: 9, reason: 'event_gap' });

    es.throwOnClose = true;
    es.emit('sync.required', 'not json');
    expect(onSync).toHaveBeenLastCalledWith({ cursor: 0, reason: 'unknown' });
  });

  it('HttpEventSubscription wires open/error listeners and removes them on close', () => {
    const es = new FakeEventSource('/x');
    const onConnected = vi.fn();
    const onError = vi.fn();
    const sub = new HttpEventSubscription(es as any, onConnected, onError);
    es.emit('open');
    es.emit('error');
    expect(onConnected).toHaveBeenCalledTimes(1);
    expect(onError).toHaveBeenCalledTimes(1);
    expect(onError).toHaveBeenCalledWith();

    const extra = vi.fn();
    sub.addEventListener('custom', extra);
    es.emit('custom');
    sub.removeEventListener('custom', extra);
    es.emit('custom');
    expect(extra).toHaveBeenCalledTimes(1);
    expect(sub.rawSource).toBe(es);

    es.throwOnClose = true;
    sub.close();
    expect(es.closed).toBe(true);
    expect(es.count('open')).toBe(0);
    expect(es.count('error')).toBe(0);
    expect(sub.rawSource).toBeNull();

    // Idempotent close and no-op listeners after close.
    expect(() => sub.close()).not.toThrow();
    expect(() => sub.addEventListener('custom', extra)).not.toThrow();
    expect(() => sub.removeEventListener('custom', extra)).not.toThrow();
    expect(es.count('custom')).toBe(0);
  });

  it('HttpEventSubscription without callbacks registers nothing', () => {
    const es = new FakeEventSource('/x');
    const sub = new HttpEventSubscription(es as any);
    expect(es.count('open')).toBe(0);
    expect(es.count('error')).toBe(0);
    sub.close();
    expect(es.closed).toBe(true);
  });

  it('sync.subscribeEvents opens a stream from the supplied cursor', () => {
    const onConnected = vi.fn();
    const sub = new HttpBackendClient().sync.subscribeEvents({
      onEvent: () => {},
      getCursor: () => 5,
      onConnected,
    });
    const es = FakeEventSource.instances[0];
    expect(es.url).toBe('/api/v1/events?cursor=5');
    es.emit('open');
    expect(onConnected).toHaveBeenCalled();
    sub.close();
    expect(es.closed).toBe(true);
  });
});

describe('opening the folder from the browser', () => {
  it('says when the folder could not be opened', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValue(
      new Response(JSON.stringify({ error: { code: 'INTERNAL', message: 'The folder does not exist.' } }), { status: 500 }),
    );
    await expect(new HttpBackendClient().jobs.openFolder()).rejects.toThrow('The folder does not exist.');
  });
});
