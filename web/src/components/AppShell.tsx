import type { ReactNode } from 'react';
import { Download, ListOrdered, LoaderCircle, Settings, Wifi, WifiOff, X } from 'lucide-react';

export type ViewMode = 'downloads' | 'queue';
export type ConnectionState = 'connecting' | 'connected' | 'reconnecting';

interface AppShellProps {
  viewMode: ViewMode;
  downloadCount: number;
  queueCount: number;
  connectionState: ConnectionState;
  /**
   * Version reported by the running application build (never hard-coded here). While it is loading, or when the
   * backend cannot report one, no version label is shown.
   */
  appVersion?: string | null;
  /** The last problem, shown above every view until it is closed. Several lines are allowed. */
  error?: string;
  onDismissError?: () => void;
  onViewModeChange: (viewMode: ViewMode) => void;
  onOpenSettings: () => void;
  children: ReactNode;
}

const viewCopy: Record<ViewMode, { title: string; description: string }> = {
  downloads: {
    title: 'Downloads',
    description: 'Add sources, monitor transfers and manage active jobs.',
  },
  queue: {
    title: 'Queue',
    description: 'Scheduler slots, priority lanes and waiting reasons.',
  },
};

const connectionCopy: Record<ConnectionState, { label: string; tone: string }> = {
  connecting: { label: 'Connecting', tone: 'bg-info' },
  connected: { label: 'Connected', tone: 'bg-success' },
  reconnecting: { label: 'Reconnecting', tone: 'bg-warning' },
};

/**
 * Labels for the build version: "v0.9.1" / "Version 0.9.1" for a numbered release; a non-numeric identity such as
 * "(devel)" is shown as reported; nothing when the version is unknown.
 */
function versionLabels(appVersion?: string | null): { compact: string; full: string } | null {
  const version = appVersion?.trim().replace(/^v(?=\d)/i, '');
  if (!version) return null;
  return /^\d/.test(version) ? { compact: `v${version}`, full: `Version ${version}` } : { compact: version, full: version };
}

function Navigation({
  compact = false,
  viewMode,
  downloadCount,
  queueCount,
  appVersion,
  onViewModeChange,
}: Pick<AppShellProps, 'viewMode' | 'downloadCount' | 'queueCount' | 'appVersion' | 'onViewModeChange'> & {
  compact?: boolean;
}) {
  const version = versionLabels(appVersion);
  const items = [
    { id: 'downloads' as const, label: 'Downloads', icon: Download, count: downloadCount },
    { id: 'queue' as const, label: 'Queue', icon: ListOrdered, count: queueCount },
  ];

  return (
    <nav
      className={compact ? 'shell-compact-nav scrollbar-thin' : 'shell-sidebar-nav'}
      aria-label={compact ? 'Compact navigation' : 'Main navigation'}
    >
      {items.map((item) => {
        const active = viewMode === item.id;
        const Icon = item.icon;
        return (
          <button
            key={item.id}
            type="button"
            className={`shell-nav-item ${compact ? 'shell-nav-item-compact' : ''} ${active ? 'is-active' : ''}`}
            aria-current={active ? 'page' : undefined}
            onClick={() => onViewModeChange(item.id)}
          >
            <Icon aria-hidden="true" />
            <span className="shell-nav-label">{item.label}</span>
            <span className="shell-count num" aria-label={`${item.count} ${item.label.toLowerCase()}`}>
              {item.count}
            </span>
          </button>
        );
      })}
      {compact && version && <span className="shell-compact-version">{version.compact}</span>}
    </nav>
  );
}

function ConnectionIndicator({ state }: { state: ConnectionState }) {
  const { label, tone } = connectionCopy[state];
  const Icon = state === 'connected' ? Wifi : state === 'connecting' ? LoaderCircle : WifiOff;

  return (
    <div className="shell-connection" aria-label={`GoDownloader ${label}`}>
      <span className={`shell-connection-dot ${tone}`} aria-hidden="true" />
      <Icon className={state === 'connecting' ? 'shell-spin' : ''} aria-hidden="true" />
      <span className="shell-connection-service">GoDownloader</span>
      <span className="shell-connection-state">{label}</span>
    </div>
  );
}

export function AppShell({
  viewMode,
  downloadCount,
  queueCount,
  connectionState,
  appVersion,
  error,
  onDismissError,
  onViewModeChange,
  onOpenSettings,
  children,
}: AppShellProps) {
  const copy = viewCopy[viewMode];
  const version = versionLabels(appVersion);

  return (
    <div className="shell-root">
      <aside className="shell-sidebar">
        <div className="shell-brand">
          <span className="shell-brand-mark">
            <Download aria-hidden="true" />
          </span>
          <span>GoDownloader</span>
        </div>

        <Navigation
          viewMode={viewMode}
          downloadCount={downloadCount}
          queueCount={queueCount}
          appVersion={appVersion}
          onViewModeChange={onViewModeChange}
        />

        <div className="shell-sidebar-footer">
          <p>GoDownloader</p>
          {version && <span>{version.full}</span>}
        </div>
      </aside>

      <div className="shell-page">
        <header className="shell-header">
          <div className="shell-header-row">
            <div className="shell-heading">
              <h1>{copy.title}</h1>
              <p>{copy.description}</p>
            </div>

            <div className="shell-header-actions">
              <ConnectionIndicator state={connectionState} />
              <button type="button" className="shell-settings" onClick={onOpenSettings}>
                <Settings aria-hidden="true" />
                <span>Settings</span>
              </button>
            </div>
          </div>

          <Navigation
            compact
            viewMode={viewMode}
            downloadCount={downloadCount}
            queueCount={queueCount}
            appVersion={appVersion}
            onViewModeChange={onViewModeChange}
          />

          {error && (
            <div
              className="flex items-start justify-between gap-3 border-t border-destructive/40 bg-destructive/15 px-4 py-2.5 text-sm text-destructive lg:px-6"
              role="alert"
            >
              <span className="scrollbar-thin max-h-32 min-w-0 overflow-y-auto whitespace-pre-line break-words">{error}</span>
              <button
                type="button"
                aria-label="Dismiss error"
                className="grid size-6 shrink-0 place-items-center rounded-md hover:bg-destructive/20"
                onClick={onDismissError}
              >
                <X className="size-4" aria-hidden="true" />
              </button>
            </div>
          )}
        </header>

        <main className="min-w-0 flex-1 px-4 py-5 lg:px-6">
          <div className="mx-auto w-full max-w-[1360px]">{children}</div>
        </main>
      </div>
    </div>
  );
}
