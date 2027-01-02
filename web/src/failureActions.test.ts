import { describe, expect, it, vi } from 'vitest';
import { errorText } from './downloadUi';
import { FAILURE_CODES, FAILURE_TEXTS, LINK_TEXTS, failureAction, newLinkHelps } from './failureActions';

const { readFileSync } = await vi.importActual<{ readFileSync: (path: string, encoding: 'utf8') => string }>('node:fs');

// The Go code is the only source of these texts. When one is reworded there, its button would silently disappear.
const goSources = [
  'job/errors.go',
  'job/manager.go',
  'job/network_controls.go',
  'job/torrent_engine.go',
  'engine/qbittorrent/client.go',
  'engine/ytdlp/analyzer.go',
  'engine/nativehttp/errors.go',
  'engine/nativehttp/ftp.go',
  'engine/nativehttp/samefile.go',
  'storage/user_text.go',
]
  .map((file) => readFileSync(`../internal/${file}`, 'utf8'))
  .join('\n');

describe('failureActions', () => {
  it.each([...FAILURE_TEXTS, ...LINK_TEXTS])('the backend still says: %s', (text) => {
    expect(goSources).toContain(text);
  });

  it.each([...FAILURE_CODES])('the backend still uses the code %s', (code) => {
    expect(goSources).toContain(`"${code}"`);
  });

  it.each([
    ['yt-dlp is unavailable. Install yt-dlp in Settings and restart GoDownloader to enable media downloads.', 'Install in Settings', 'dependencies'],
    ['Media analysis failed: yt-dlp analysis failed: n challenge solving failed (This site may require a JavaScript runtime for yt-dlp, such as Deno. Install Deno in Settings > Dependencies (then restart GoDownloader), or install it yourself and add it to PATH, and retry.)', 'Install in Settings', 'dependencies'],
    ['ffmpeg not found (This download needs FFmpeg and FFprobe. Install FFmpeg in Settings > Dependencies (then restart GoDownloader).)', 'Install in Settings', 'dependencies'],
    ['Waiting for qBittorrent: qBittorrent is not reachable at http://localhost:8081. GoDownloader retries automatically.', 'Set up qBittorrent', 'torrents'],
    ['Failed to add torrent: qBittorrent refused the user name or password. Check them in Settings > Torrents.', 'Set up qBittorrent', 'torrents'],
    ['Media analysis failed: Sign in to confirm (This site requires you to be signed in. In Settings > Media Auth, choose a browser.)', 'Set up sign-in', 'media-auth'],
    ['media auth preparation failed: imported cookies could not be decrypted', 'Set up sign-in', 'media-auth'],
    ['aria2 supports only HTTP proxies. Choose the built-in engine in Settings > Direct Downloads, or use an HTTP proxy.', 'Open download settings', 'direct'],
    ['aria2 supports only HTTP proxies. Use an HTTP proxy, or add the link again with the built-in engine.', 'Open network settings', 'network'],
    ['Torrents work only with HTTP and SOCKS5 proxies. Choose another proxy for the torrent or in Settings > Network.', 'Open network settings', 'network'],
    ['The proxy asks for a user name and password (407). Check Settings > Network.', 'Open network settings', 'network'],
    ['The proxy could not be reached. GoDownloader tries again automatically.', 'Open network settings', 'network'],
    ['Not enough free space on C:. 5.0 GiB needed, 1.0 GiB free.', 'Open storage settings', 'storage'],
    ['The file is downloaded, but it could not be saved to D:\\x: the drive is full. Retry saves it without downloading again.', 'Open storage settings', 'storage'],
    [errorText('insufficient free space in C:\\x (free: 1, required: 2, reserve: 1, remaining: 1)'), 'Open storage settings', 'storage'],
  ])('%s', (text, label, section) => {
    expect(failureAction(text)).toEqual({ label, section });
  });

  it.each([
    'The server asks for a sign-in (401). Open the link in your browser and copy a fresh download link, or add the user name and password to the link.',
    'The server refused access to the file (403). The link may have expired or may need a sign-in.',
    'This torrent already exists in qBittorrent outside GoDownloader.',
    'yt-dlp was updated. Quit GoDownloader completely and start it again to use media downloads (closing the window to the tray does not restart it).',
    'No network connection. GoDownloader continues as soon as it is back.',
    'aria2 does not use the proxy that is set in Windows. This download has its own proxy choice. Add the link again with the built-in engine, or with another proxy setting.',
  ])('offers no button for: %s', (text) => {
    expect(failureAction(text)).toBeNull();
  });

  it.each([
    'The server refused access to the file (403). The link may have expired or may need a sign-in. The part already downloaded is kept.',
    'The file was not found on the server (410).',
    'The server sent a web page instead of the file. The link may have expired or may need you to sign in.',
    'The new link leads to a different file. The part already downloaded is kept.',
  ])('another link helps after: %s', (text) => {
    expect(newLinkHelps(text)).toBe(true);
    expect(failureAction(text)).toBeNull();
  });

  it.each([
    'The server reported an error (503).',
    'The proxy did not accept the user name and password. Check Settings > Network.',
    'There is not enough space on the drive.',
  ])('another link does not help after: %s', (text) => {
    expect(newLinkHelps(text)).toBe(false);
  });

  it('prefers the code of an error to its text', () => {
    expect(failureAction('Something else', 'QBIT_AUTH_FAILED')?.section).toBe('torrents');
    expect(failureAction('The proxy could not be reached.', 'ENGINE_ERROR')?.section).toBe('network');
  });
});
