// What the extension says and sends, without calling the browser, so that it can be tested (web/src/extension.test.js).

/** The name GoDownloader registers in the browser. */
export const HOST = 'com.godownloader.browser';

export const TITLE = 'GoDownloader';

const WEB = ['http://*/*', 'https://*/*'];

/** Entries of the right-click menu. */
export const MENU = [
  { id: 'link', title: 'Download link with GoDownloader', contexts: ['link'] },
  { id: 'image', title: 'Download picture with GoDownloader', contexts: ['image'] },
  { id: 'video', title: 'Download video with GoDownloader', contexts: ['video'] },
  { id: 'audio', title: 'Download audio with GoDownloader', contexts: ['audio'] },
  {
    id: 'page',
    title: 'Download video from this page with GoDownloader',
    contexts: ['page', 'video', 'audio'],
    documentUrlPatterns: WEB,
  },
];

/** The address of a web page without its fragment, user name and password, or undefined for other pages. */
export function pageAddress(address) {
  if (!URL.canParse(address ?? '')) return undefined;
  const url = new URL(address);
  if (url.protocol !== 'http:' && url.protocol !== 'https:') return undefined;
  url.hash = '';
  url.username = '';
  url.password = '';
  return url.href;
}

/** Makes the message for a click in the menu: { request } or { error }. */
export function requestFor(info) {
  const kinds = { link: 'link', page: 'page' };
  const kind = kinds[info.menuItemId] ?? 'media';
  const url = { link: info.linkUrl, page: info.pageUrl, media: info.srcUrl }[kind];
  if (!url) return { error: 'The browser does not tell the address of this. Try the link or the page instead.' };
  if (/^(blob|data):/i.test(url)) {
    if (kind === 'media' && info.menuItemId !== 'image') {
      return { error: 'This video or audio has no address of its own. Right-click it again and choose “Download video from this page with GoDownloader”.' };
    }
    return { error: 'This exists only inside the page and has no address. Save it with the browser instead.' };
  }
  const allowed = kind === 'link' ? /^(https?|ftps?|magnet):/i : /^https?:/i;
  if (!allowed.test(url)) {
    return { error: 'GoDownloader can download only web addresses (http and https), FTP addresses (ftp and ftps) and magnet links.' };
  }
  const request = { v: 1, type: 'add', kind, url };
  // Like the browser: inside a frame, the page is the one in the frame.
  const referrer = kind === 'page' ? undefined : pageAddress(info.frameUrl) ?? pageAddress(info.pageUrl);
  if (referrer) request.referrer = referrer;
  return { request };
}

/** Chromium waits 15 seconds for an answer to onDeterminingFilename and then goes on by itself. */
export const GIVE_UP_AFTER = 10_000;

/** GoDownloader takes nothing after this, so that its answer arrives in time (answerTime in internal/browserhost/host.go). */
const DECIDE_WITHIN = 8_000;

/** Makes the message that offers a download of the browser to GoDownloader, or undefined when the browser keeps it. */
export function takeRequest(item, now = Date.now()) {
  const size = item.totalBytes;
  if (item.byExtensionId || item.incognito || item.state !== 'in_progress' || !(size > 0)) return undefined;
  if (now - Date.parse(item.startTime) > 30_000) return undefined; // resumed: a part of it is already here
  const url = item.url;
  const finalUrl = item.finalUrl || url;
  const addresses = [url, finalUrl];
  if (!addresses.every((address) => /^https?:/i.test(address ?? '') && URL.canParse(address))) return undefined;
  const names = [item.filename ?? '', ...addresses.map((address) => new URL(address).pathname)];
  if (/bittorrent/i.test(item.mime ?? '') || names.some((name) => /\.torrent$/i.test(name))) return undefined;
  const request = { v: 1, type: 'take', id: crypto.randomUUID(), url, size, until: now + DECIDE_WITHIN };
  if (finalUrl !== url) request.finalUrl = finalUrl;
  const name = (item.filename ?? '').split(/[\\/]/).pop();
  if (name) request.name = name; // a page can name a file that its server does not name
  const referrer = pageAddress(item.referrer);
  if (referrer) request.referrer = referrer;
  return request;
}

/** Whether the browser has no GoDownloader to talk to, so that no message arrived anywhere. */
export function isNotConnected(message) {
  return /not found|not registered|forbidden/i.test(message ?? '');
}

/** Explains why the browser could not talk to GoDownloader. */
export function connectionProblem(message) {
  if (isNotConnected(message)) {
    return 'This browser is not connected. Open GoDownloader, go to Settings > Browser and switch this browser on.';
  }
  return 'GoDownloader does not answer. Open GoDownloader and try again.';
}

/** The text of the popup for the answer to a ping. */
export function connectionState(answer) {
  if (!answer?.ok) return answer?.error || connectionProblem();
  return answer.running
    ? `Connected to GoDownloader ${answer.app}.`
    : `Ready. GoDownloader ${answer.app} is closed and starts with your next download.`;
}
