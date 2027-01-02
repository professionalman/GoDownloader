import type { DirectEngine } from '../../types';

interface EngineChoiceProps {
  engine: DirectEngine;
  onEngineChange: (engine: DirectEngine) => void;
  /** How many of the links are plain web links. */
  directLinks: number;
  linkCount: number;
  /** The proxy of these downloads is the one that is set in Windows. */
  windowsProxy: boolean;
  disabled?: boolean;
}

/** Which program loads the plain web links. Videos, torrents, FTP and Google Drive links always have their own. */
export function EngineChoice({ engine, onEngineChange, directLinks, linkCount, windowsProxy, disabled }: EngineChoiceProps) {
  const hints =
    engine === 'aria2'
      ? [
          'aria2 has to be installed and running. It works only with HTTP proxies, and an expired link cannot be replaced later.',
          ...(windowsProxy ? ['aria2 does not use the proxy that is set in Windows.'] : []),
        ]
      : ['GoDownloader loads the file itself. Nothing else is needed.'];
  if (directLinks < linkCount) {
    hints.push(`Used for ${directLinks} of ${linkCount} links. The others need their own engine.`);
  }

  return (
    <div className="grid gap-x-3 gap-y-1 sm:grid-cols-3">
      <div className="space-y-1">
        <label htmlFor="download-engine-select" className="text-xs font-medium text-muted-foreground">
          Download engine
        </label>
        <select
          id="download-engine-select"
          aria-describedby="download-engine-hint"
          value={engine}
          onChange={(e) => onEngineChange(e.target.value as DirectEngine)}
          disabled={disabled}
          className="h-8 w-full rounded-md border border-border bg-surface-2 px-3 text-xs text-foreground outline-none focus:border-primary disabled:opacity-50"
        >
          <option value="native_http">Built-in engine</option>
          <option value="aria2">aria2</option>
        </select>
      </div>
      <p id="download-engine-hint" className="self-end text-xs text-muted-foreground sm:col-span-2">
        {hints.join(' ')}
      </p>
    </div>
  );
}
