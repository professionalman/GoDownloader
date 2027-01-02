import { readFileSync } from 'node:fs';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { GIVE_UP_AFTER, HOST, takeRequest } from '../../extension/shared.js';

const file = {
  id: 7,
  url: 'https://example.com/get?id=1',
  finalUrl: 'https://cdn.example.com/a.zip?token=1',
  referrer: 'https://me:secret@example.com/list#part',
  filename: 'a.zip',
  mime: 'application/zip',
  state: 'in_progress',
  incognito: false,
  totalBytes: 1234,
  bytesReceived: 0,
};
const download = (changes = {}) => ({ ...file, startTime: new Date().toISOString(), ...changes });

describe('browser extension: which downloads it offers', () => {
  it('sends the clicked address, the last one, the page and the size', () => {
    const now = Date.now();
    const request = takeRequest(download(), now);
    expect(request).toEqual({
      v: 1, type: 'take', id: expect.stringMatching(/^[0-9a-f-]{36}$/), url: file.url, finalUrl: file.finalUrl,
      name: 'a.zip', referrer: 'https://example.com/list', size: 1234, until: expect.any(Number),
    });
    expect(request.until).toBeGreaterThan(now);
    // Chromium itself waits 15 seconds.
    expect(request.until).toBeLessThan(now + GIVE_UP_AFTER - 1500);
    expect(GIVE_UP_AFTER).toBeLessThan(13_000);
    expect(takeRequest(download()).id).not.toBe(request.id);
    const direct = takeRequest(download({ finalUrl: file.url, referrer: '' }));
    expect(direct).not.toHaveProperty('finalUrl');
    expect(direct).not.toHaveProperty('referrer');
  });

  it('sends the name that the page gives the file, without a folder', () => {
    expect(takeRequest(download({ filename: 'Invoice 2026-12.pdf' })).name).toBe('Invoice 2026-12.pdf');
    expect(takeRequest(download({ filename: 'C:\\Users\\me\\Downloads\\a.zip' })).name).toBe('a.zip');
    expect(takeRequest(download({ filename: '' }))).not.toHaveProperty('name');
  });

  it.each([
    ['of an extension', { byExtensionId: 'abc' }],
    ['in a private window', { incognito: true }],
    ['that is finished', { state: 'complete' }],
    ['that was interrupted', { state: 'interrupted' }],
    ['that is resumed', { startTime: new Date(Date.now() - 60_000).toISOString() }],
    ['of unknown size', { totalBytes: -1 }],
    ['of unknown size (0)', { totalBytes: 0 }],
    ['from a page', { url: 'blob:https://example.com/1', finalUrl: 'blob:https://example.com/1' }],
    ['with its content in the address', { url: 'data:text/plain,a', finalUrl: 'data:text/plain,a' }],
    ['from the PC', { url: 'file:///C:/a.zip', finalUrl: 'file:///C:/a.zip' }],
    ['from an FTP server', { url: 'ftp://example.com/a.zip', finalUrl: 'ftp://example.com/a.zip' }],
    ['without an address', { url: '', finalUrl: '' }],
    ['of a torrent by its name', { filename: 'a.TORRENT' }],
    ['of a torrent by its address', { finalUrl: 'https://example.com/a.torrent?x=1' }],
    ['of a torrent by its type', { mime: 'application/x-bittorrent' }],
  ])('leaves a download %s alone', (_, changes) => {
    expect(takeRequest(download(changes))).toBeUndefined();
  });
});

describe('browser extension: taking over a download', () => {
  let item; // as the browser knows it, undefined when it was erased
  let stored;
  let listeners;
  let badge;
  let api;

  async function start(answer) {
    item = download();
    stored = {};
    listeners = {};
    badge = '';
    const on = (name) => ({ addListener: (listener) => { listeners[name] = listener; } });
    api = {
      action: {
        setBadgeText: vi.fn(async ({ text }) => { badge = text; }), getBadgeText: vi.fn(async () => badge), setBadgeBackgroundColor: vi.fn(async () => {}),
        setTitle: vi.fn(async () => {}), openPopup: vi.fn(async () => {}),
      },
      contextMenus: { removeAll: vi.fn(async () => {}), create: vi.fn(), onClicked: on('click') },
      runtime: { sendNativeMessage: vi.fn(answer), onInstalled: on('installed') },
      storage: { local: { get: vi.fn(async (defaults) => ({ ...defaults, ...stored })) } },
      downloads: {
        onDeterminingFilename: on('filename'),
        search: vi.fn(async () => (item ? [{ ...item }] : [])),
        cancel: vi.fn(async () => { if (item?.state === 'in_progress') Object.assign(item, { state: 'interrupted', error: 'USER_CANCELED' }); }),
        erase: vi.fn(async () => { item = undefined; return [7]; }),
      },
    };
    vi.stubGlobal('chrome', api);
    vi.resetModules();
    await import('../../extension/background.js');
  }

  /** Fires the event and returns what the browser gets to hear. */
  async function begin(changes) {
    const suggest = vi.fn();
    expect(listeners.filename(download(changes), suggest)).toBe(true);
    await vi.advanceTimersByTimeAsync(0);
    return suggest;
  }
  const sent = () => api.runtime.sendNativeMessage.mock.calls.map(([, message]) => message);

  beforeEach(() => vi.useFakeTimers());
  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it('ends the download in the browser only after GoDownloader has taken it', async () => {
    let give;
    await start(() => new Promise((resolve) => { give = resolve; }));
    const suggest = await begin();
    expect(api.runtime.sendNativeMessage).toHaveBeenCalledExactlyOnceWith(HOST, expect.objectContaining({ type: 'take', url: file.url }));
    expect(api.downloads.cancel).not.toHaveBeenCalled();
    give({ ok: true });
    await vi.advanceTimersByTimeAsync(0);
    expect(api.downloads.cancel).toHaveBeenCalledExactlyOnceWith(7);
    expect(item).toBeUndefined();
    expect(suggest).not.toHaveBeenCalled();
    expect(api.action.setBadgeText).toHaveBeenLastCalledWith({ text: '✓' });
    await vi.advanceTimersByTimeAsync(GIVE_UP_AFTER);
    expect(api.action.setBadgeText).toHaveBeenLastCalledWith({ text: '' });
    expect(sent()).toHaveLength(1);
  });

  it('leaves a problem of the menu on the icon until the user has read it', async () => {
    await start(async (_, message) => (message.type === 'add' ? { ok: false, error: 'The link is wrong.' } : { ok: true }));
    api.action.openPopup.mockRejectedValue(new Error('not now'));
    await listeners.click({ menuItemId: 'link', linkUrl: 'https://example.com/b.zip' });
    expect(badge).toBe('!');
    await begin();
    await vi.advanceTimersByTimeAsync(GIVE_UP_AFTER);
    expect(item).toBeUndefined();
    expect(badge).toBe('!');
    expect(api.action.setTitle).toHaveBeenLastCalledWith({ title: 'The link is wrong.' });
  });

  it('takes a download also when the icon cannot be read', async () => {
    await start(async () => ({ ok: true }));
    api.action.getBadgeText.mockRejectedValue(new Error('no'));
    const suggest = await begin();
    expect(item).toBeUndefined();
    expect(suggest).not.toHaveBeenCalled();
    expect(sent()).toHaveLength(1);
  });

  it.each([
    ['GoDownloader refuses it', async () => ({ ok: false, error: 'No.' })],
    ['GoDownloader is too old', async () => ({ ok: false, error: 'The browser extension and GoDownloader do not fit together.' })],
    ['the browser is not connected', async () => { throw new Error('Specified native messaging host not found.'); }],
  ])('leaves it to the browser without a word when %s', async (_, answer) => {
    await start(answer);
    const suggest = await begin();
    expect(suggest).toHaveBeenCalledExactlyOnceWith();
    expect(api.downloads.cancel).not.toHaveBeenCalled();
    expect(api.action.setBadgeText).not.toHaveBeenCalled();
    expect(api.action.openPopup).not.toHaveBeenCalled();
    expect(sent()).toHaveLength(1);
  });

  it('leaves everything to the browser while the switch is off', async () => {
    await start(async () => ({ ok: true }));
    stored = { takeover: false };
    expect(await begin()).toHaveBeenCalledOnce();
    expect(sent()).toEqual([]);
  });

  it('asks nobody about a download that it leaves alone', async () => {
    await start(async () => ({ ok: true }));
    expect(await begin({ incognito: true })).toHaveBeenCalledOnce();
    expect(sent()).toEqual([]);
  });

  it('goes on when the switch cannot be read', async () => {
    await start(async () => ({ ok: true }));
    api.storage.local.get.mockRejectedValue(new Error('broken'));
    expect(await begin()).toHaveBeenCalledOnce();
    api.storage.local.get.mockImplementation(() => { throw new Error('broken'); });
    expect(await begin()).toHaveBeenCalledOnce();
    expect(sent()).toEqual([]);
  });

  it('takes the download back when the answer is lost', async () => {
    await start(async (_, message) => {
      if (message.type === 'take') throw new Error('Native host has exited.');
      return { ok: true };
    });
    const suggest = await begin();
    expect(suggest).toHaveBeenCalledOnce();
    expect(sent()[1]).toEqual({ v: 1, type: 'drop', id: sent()[0].id });
    expect(item.state).toBe('in_progress');
  });

  it('goes on after its own time limit, also when a late answer comes', async () => {
    let give;
    await start((_, message) => (message.type === 'take' ? new Promise((resolve) => { give = resolve; }) : Promise.reject(new Error('gone'))));
    const suggest = await begin();
    await vi.advanceTimersByTimeAsync(GIVE_UP_AFTER - 100);
    expect(suggest).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(200);
    expect(suggest).toHaveBeenCalledOnce();
    expect(sent()[1]).toMatchObject({ type: 'drop' });
    give({ ok: true });
    await vi.advanceTimersByTimeAsync(GIVE_UP_AFTER);
    expect(suggest).toHaveBeenCalledOnce();
    expect(api.downloads.cancel).not.toHaveBeenCalled();
    expect(api.action.setBadgeText).not.toHaveBeenCalled();
  });

  it.each([
    ['the browser was faster', () => { item.state = 'complete'; }],
    ['the browser was faster than the cancel', () => { api.downloads.cancel.mockImplementation(async () => { item.state = 'complete'; }); }],
    ['the cancel fails', () => { api.downloads.cancel.mockRejectedValue(new Error('no')); }],
    ['the cancel does nothing', () => { api.downloads.cancel.mockResolvedValue(undefined); }],
    ['the user has cancelled it', () => { Object.assign(item, { state: 'interrupted', error: 'USER_CANCELED' }); }],
    ['the user has removed it', () => { item = undefined; }],
  ])('gives the download back when %s', async (_, happens) => {
    await start(async (_host, message) => {
      if (message.type === 'take') happens();
      return { ok: true };
    });
    const suggest = await begin();
    expect(suggest).toHaveBeenCalledOnce();
    expect(sent().map((message) => message.type)).toEqual(['take', 'drop']);
    expect(api.downloads.erase).not.toHaveBeenCalled();
    expect(api.action.setBadgeText).not.toHaveBeenCalled();
  });

  it('keeps what was taken when the browser removes a cancelled download by itself', async () => {
    await start(async () => ({ ok: true }));
    api.downloads.cancel.mockImplementation(async () => { item = undefined; });
    const suggest = await begin();
    expect(sent()).toHaveLength(1);
    expect(suggest).not.toHaveBeenCalled();
  });

  it('keeps what was taken when the server has ended the connection of the browser', async () => {
    await start(async () => {
      Object.assign(item, { state: 'interrupted', error: 'NETWORK_FAILED' });
      return { ok: true };
    });
    await begin();
    expect(sent()).toHaveLength(1);
    expect(item).toBeUndefined();
  });
});

describe('browser extension: the switch in the popup', () => {
  async function open(storage) {
    document.body.innerHTML = readFileSync('../extension/popup.html', 'utf8').match(/<body>([\s\S]*)<\/body>/)[1];
    vi.stubGlobal('chrome', {
      action: { getTitle: async () => 'GoDownloader', getBadgeText: async () => '' },
      runtime: { sendNativeMessage: async () => ({ ok: true, app: '1.2.3', running: true }) },
      storage,
    });
    vi.resetModules();
    await import('../../extension/popup.js');
    return document.getElementById('takeover');
  }
  afterEach(() => {
    vi.unstubAllGlobals();
    document.body.innerHTML = '';
  });

  it('is on until the user turns it off', async () => {
    const set = vi.fn(async () => {});
    const box = await open({ local: { get: async (defaults) => defaults, set } });
    expect(box.checked).toBe(true);
    expect(document.getElementById('takeover-row').hidden).toBe(false);
    expect(document.getElementById('restart').hidden).toBe(true);
    box.click();
    expect(set).toHaveBeenLastCalledWith({ takeover: false });
    expect((await open({ local: { get: async () => ({ takeover: false }), set } })).checked).toBe(false);
  });

  it('asks for a restart while the browser still runs version 1.1', async () => {
    await open(undefined);
    expect(document.getElementById('takeover-row').hidden).toBe(true);
    expect(document.getElementById('restart').hidden).toBe(false);
    expect(document.getElementById('state').textContent).toBe('Connected to GoDownloader 1.2.3.');
  });
});
