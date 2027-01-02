import { useEffect, useState } from 'react';
import { getBrowserSettings, openExtensionFolder, setBrowserConnected, type BrowserSettings } from '../api';

/** Where each browser lists its extensions. Such addresses open only from the address bar. */
const EXTENSION_PAGES: Record<string, string> = {
  chrome: 'chrome://extensions',
  edge: 'edge://extensions',
  chromium: 'brave://extensions',
};

/** Why all downloads stay in the browser at the moment. */
const OBSTACLES: Record<string, string> = {
  secret_header: 'because a secret header is set in Settings > Network. A website could start a download by itself and would get it. A right-click still works.',
  download_times: 'because GoDownloader may download only at certain times (Settings > General). What you add with a right-click waits for them.',
  aria2_proxy: 'because aria2 cannot use your proxy. Choose the built-in engine in Settings > Direct Downloads, or another proxy in Settings > Network.',
  aria2_closed: 'because aria2 is chosen in Settings > Direct Downloads and does not answer. Start aria2, or choose the built-in engine.',
};

function messageOf(reason: unknown): string {
  return reason instanceof Error ? reason.message : 'This did not work. Try again.';
}

function CopyText({ text, label }: { text: string; label: string }) {
  const [copied, setCopied] = useState(false);
  useEffect(() => {
    if (!copied) return;
    const timer = setTimeout(() => setCopied(false), 2000);
    return () => clearTimeout(timer);
  }, [copied]);
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(text);
      setCopied(true);
    } catch {
      // The text stays selectable.
    }
  };
  return (
    <span className="mt-1 flex items-center gap-2">
      <code className="min-w-0 select-all break-all rounded bg-surface-2 px-1.5 py-0.5 text-xs text-foreground">{text}</code>
      <button type="button" className="btn btn-sm btn-secondary shrink-0" aria-label={label} onClick={() => void copy()}>{copied ? 'Copied' : 'Copy'}</button>
    </span>
  );
}

/** Settings > Browser: which browsers may pass downloads on, and how to add the extension (desktop only). */
export function BrowserPanel() {
  const [settings, setSettings] = useState<BrowserSettings | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');

  const attempt = async (action: () => Promise<BrowserSettings | void>) => {
    setBusy(true);
    setError('');
    try {
      const updated = await action();
      if (updated) setSettings(updated);
    } catch (reason: unknown) {
      setError(messageOf(reason));
    } finally {
      setBusy(false);
    }
  };

  useEffect(() => {
    getBrowserSettings().then(setSettings).catch((reason: unknown) => setError(messageOf(reason)));
  }, []);

  const connected = settings?.browsers.filter((browser) => browser.connected) ?? [];
  const edgeUsesOthers = connected.length > 0 && !connected.some((browser) => browser.id === 'edge');
  return (
    <div className="max-w-xl space-y-5">
      {error && <p role="alert" className="rounded-md border border-destructive/50 bg-destructive/10 p-2.5 text-xs text-destructive">{error}</p>}

      <div className="space-y-3">
        {settings?.browsers.map((browser) => (
          <label key={browser.id} className="flex cursor-pointer items-center gap-3">
            <input
              type="checkbox"
              checked={browser.connected}
              disabled={busy}
              onChange={(event) => { const on = event.target.checked; void attempt(() => setBrowserConnected(browser.id, on)); }}
              className="size-4 rounded border-border text-primary focus:ring-primary disabled:opacity-50"
            />
            <span className="text-sm font-medium text-foreground">{browser.name}</span>
          </label>
        ))}
        {edgeUsesOthers && <p className="text-xs text-muted-foreground">Microsoft Edge also accepts the connection of another browser, so the extension can work there too.</p>}
      </div>

      {settings && connected.length > 0 && (
        <section className="space-y-3 border-t border-border pt-4" aria-labelledby="add-extension-title">
          <div>
            <h4 id="add-extension-title" className="text-sm font-semibold tracking-tight">Add the extension to your browser</h4>
            <p className="mt-0.5 text-xs text-muted-foreground">It comes with GoDownloader and not from a web store, so it is added by hand. You need to do this once for each browser.</p>
          </div>
          <ol className="list-decimal space-y-3 pl-5 text-sm">
            <li>
              Open the extensions page: paste this into the address bar of the browser.
              {connected.map((browser) => <CopyText key={browser.id} text={EXTENSION_PAGES[browser.id]} label={`Copy the address for ${browser.name}`} />)}
            </li>
            <li>Switch on <strong>Developer mode</strong> on that page and leave it on. Without it, the browser switches the extension off.</li>
            <li>
              Click <strong>Load unpacked</strong> and choose this folder. You can paste the path into the window that opens.
              <CopyText text={settings.extensionFolder} label="Copy the folder" />
              <button type="button" className="btn btn-sm btn-secondary mt-2" disabled={busy} onClick={() => void attempt(openExtensionFolder)}>Show the folder</button>
            </li>
            <li>Click the puzzle symbol of the browser and pin GoDownloader. Its icon then shows whether a download was added.</li>
          </ol>
          <p className="text-xs text-muted-foreground">From then on, GoDownloader takes over the files that you download in this browser. “Save link as” goes to GoDownloader too, and no folder is asked for. What only the browser can load, for example after a sign-in, stays there, and so does what GoDownloader could not begin at once. To turn this off, click the icon of GoDownloader in the browser. Do that if you use a VPN or proxy extension: GoDownloader does not go through it, and websites would see your own IP address.</p>
          {settings.obstacle && OBSTACLES[settings.obstacle] && <p role="status" className="rounded-md border border-warning/50 bg-warning/10 p-2.5 text-xs text-foreground">Downloads stay in the browser at the moment, {OBSTACLES[settings.obstacle]}</p>}
          <p className="text-xs text-muted-foreground">You can also right-click a link, a picture, a video or a page and choose the entry that ends with “with GoDownloader”. If GoDownloader is closed, it starts by itself.</p>
          <p className="text-xs text-muted-foreground">Your browser may remind you that extensions in developer mode are installed. Keep this one on. To stop using it, switch the browser off above and remove the extension on the extensions page.</p>
        </section>
      )}
    </div>
  );
}
