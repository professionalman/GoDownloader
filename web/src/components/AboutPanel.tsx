import thirdPartyNotices from '../generated/third-party-notices.md?raw';
import { UpdatePanel } from './UpdatePanel';

/** Settings > About: version and updates, plus what GoDownloader includes and uses (full third-party licence texts). */
export function AboutPanel() {
  return (
    <div className="space-y-3" data-testid="about-panel">
      <UpdatePanel />
      <p className="text-sm text-muted-foreground" data-testid="app-licence">
        GoDownloader is open-source software licensed under the Apache License, Version 2.0. Copyright 2026 The GoDownloader Authors.
      </p>
      <p className="text-sm text-muted-foreground">
        GoDownloader includes open-source software from other projects. Their licences and notices are listed below.
        yt-dlp, Deno, aria2, qBittorrent and FFmpeg are separate programs that GoDownloader does not ship; the notices
        explain how they are used and where their source code is available.
      </p>
      <pre
        className="max-h-[55vh] overflow-auto whitespace-pre-wrap rounded-md border border-border bg-muted/30 p-3 text-xs"
        aria-label="Third-party software notices"
        tabIndex={0}
      >
        {thirdPartyNotices}
      </pre>
    </div>
  );
}
