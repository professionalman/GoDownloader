import { describe, expect, it, vi } from 'vitest';
import { connectionProblem, connectionState, HOST, MENU, pageAddress, requestFor } from '../../extension/shared.js';

const page = 'https://me:secret@example.com/list?id=1#part';

describe('browser extension: what a click sends', () => {
  it('sends the clicked address and the page without its private parts', () => {
    expect(requestFor({ menuItemId: 'link', linkUrl: 'https://example.com/a.zip', pageUrl: page })).toEqual({
      request: { v: 1, type: 'add', kind: 'link', url: 'https://example.com/a.zip', referrer: 'https://example.com/list?id=1' },
    });
    expect(requestFor({ menuItemId: 'link', linkUrl: 'magnet:?xt=urn:btih:abc', pageUrl: 'file:///C:/private.html' })).toEqual({
      request: { v: 1, type: 'add', kind: 'link', url: 'magnet:?xt=urn:btih:abc' },
    });
    expect(requestFor({ menuItemId: 'link', linkUrl: 'ftp://example.com/a.zip', pageUrl: 'file:///C:/private.html' })).toEqual({
      request: { v: 1, type: 'add', kind: 'link', url: 'ftp://example.com/a.zip' },
    });
    // In a frame, such as an embedded player, the browser would name the page of the frame.
    for (const [frameUrl, referrer] of [['https://player.example/1', 'https://player.example/1'], ['about:srcdoc', 'https://example.com/list?id=1']]) {
      expect(requestFor({ menuItemId: 'video', srcUrl: 'https://example.com/a.mp4', pageUrl: page, frameUrl }).request).toMatchObject({ referrer });
    }
    // A picture inside a link: each menu entry sends its own address.
    expect(requestFor({ menuItemId: 'image', srcUrl: 'https://example.com/a.png', linkUrl: 'https://example.com/b', pageUrl: page }).request)
      .toMatchObject({ kind: 'media', url: 'https://example.com/a.png' });
    expect(requestFor({ menuItemId: 'page', pageUrl: 'https://example.com/watch?v=1' })).toEqual({
      request: { v: 1, type: 'add', kind: 'page', url: 'https://example.com/watch?v=1' },
    });
  });

  it.each([
    ['video', 'blob:https://example.com/1', /Download video from this page/],
    ['audio', 'blob:https://example.com/1', /Download video from this page/],
    ['image', 'data:image/png;base64,AA', /Save it with the browser/],
    ['image', undefined, /does not tell the address/],
    ['image', 'chrome://favicon/x', /only web addresses/],
    ['video', 'magnet:?xt=1', /only web addresses/],
    ['video', 'ftp://example.com/a.mp4', /only web addresses/],
  ])('explains why a %s at %s cannot be downloaded', (menuItemId, srcUrl, text) => {
    const { request, error } = requestFor({ menuItemId, srcUrl, pageUrl: page });
    expect(request).toBeUndefined();
    expect(error).toMatch(text);
  });

  it('refuses links that are no downloads', () => {
    for (const linkUrl of ['javascript:void(0)', 'mailto:a@example.com', 'file:///C:/a']) {
      expect(requestFor({ menuItemId: 'link', linkUrl, pageUrl: page }).error).toBeTruthy();
    }
  });

  it('takes no address from pages that are not on the web', () => {
    for (const address of [undefined, '', 'chrome://extensions/', 'about:blank']) expect(pageAddress(address)).toBeUndefined();
  });
});

it('tells the state of the connection', () => {
  expect(connectionState({ ok: true, app: '1.2.3', running: true })).toBe('Connected to GoDownloader 1.2.3.');
  expect(connectionState({ ok: true, app: '1.2.3' })).toMatch(/is closed and starts with your next download/);
  expect(connectionState({ ok: false, error: 'Text from GoDownloader' })).toBe('Text from GoDownloader');
  expect(connectionProblem('Specified native messaging host not found.')).toMatch(/Settings > Browser/);
  expect(connectionProblem('Native host has exited.')).toMatch(/does not answer/);
});

describe('browser extension: the service worker', () => {
  async function start(sendNativeMessage) {
    const listeners = {};
    const action = {
      setBadgeText: vi.fn(async () => {}),
      setBadgeBackgroundColor: vi.fn(async () => {}),
      setTitle: vi.fn(async () => {}),
      openPopup: vi.fn(async () => {}),
    };
    const contextMenus = {
      removeAll: vi.fn(async () => {}),
      create: vi.fn(),
      onClicked: { addListener: (listener) => { listeners.click = listener; } },
    };
    vi.stubGlobal('chrome', {
      action,
      contextMenus,
      runtime: { sendNativeMessage, onInstalled: { addListener: (listener) => { listeners.installed = listener; } } },
    });
    vi.resetModules();
    await import('../../extension/background.js');
    return { listeners, action, contextMenus };
  }

  it('adds the menu and passes a click on', async () => {
    const send = vi.fn(async () => ({ ok: true, app: '1.2.3' }));
    const { listeners, action, contextMenus } = await start(send);
    await listeners.installed();
    expect(contextMenus.create.mock.calls.map(([entry]) => entry.id)).toEqual(MENU.map((entry) => entry.id));

    await listeners.click({ menuItemId: 'link', linkUrl: 'https://example.com/a.zip', pageUrl: page });
    expect(send).toHaveBeenCalledExactlyOnceWith(HOST, expect.objectContaining({ url: 'https://example.com/a.zip' }));
    expect(action.setBadgeText).toHaveBeenLastCalledWith({ text: '✓' });
    expect(action.openPopup).not.toHaveBeenCalled();
  });

  it.each([
    ['an answer', async () => ({ ok: false, error: 'No room on the drive.' }), 'No room on the drive.'],
    ['the browser', async () => { throw new Error('Specified native messaging host not found.'); }, expect.stringContaining('Settings > Browser')],
  ])('shows a problem that comes from %s', async (_, send, title) => {
    const { listeners, action } = await start(send);
    action.openPopup.mockRejectedValue(new Error('no window'));
    await listeners.click({ menuItemId: 'link', linkUrl: 'https://example.com/a.zip', pageUrl: page });
    expect(action.setTitle).toHaveBeenLastCalledWith({ title });
    expect(action.setBadgeText).toHaveBeenLastCalledWith({ text: '!' });
    expect(action.openPopup).toHaveBeenCalledOnce();
  });

  it('keeps a problem that follows a success', async () => {
    vi.useFakeTimers();
    try {
      const send = vi.fn().mockResolvedValueOnce({ ok: true }).mockResolvedValueOnce({ ok: false, error: 'No.' });
      const { listeners, action } = await start(send);
      const click = { menuItemId: 'link', linkUrl: 'https://example.com/a.zip', pageUrl: page };
      await listeners.click(click);
      await listeners.click(click);
      await vi.advanceTimersByTimeAsync(10_000);
      expect(action.setBadgeText).toHaveBeenLastCalledWith({ text: '!' });
      expect(action.setTitle).toHaveBeenLastCalledWith({ title: 'No.' });
    } finally {
      vi.useRealTimers();
    }
  });
});
