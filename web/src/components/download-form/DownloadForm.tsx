import React, { useState } from 'react';
import { Layers, SlidersHorizontal, Settings2 } from 'lucide-react';
import type {
  AddDownloadsResult,
  SharedFile,
  AppSettings,
  DirectEngine,
  JobPriority,
  FilenameConflictPolicy,
  JobNetworkPolicyOverride,
  SeedingPolicy,
} from '../../types';
import type { SettingsSection } from '../../settingsSections';
import { directEngineInUse, errorText, hideCredentials, usesBuiltInTorrents } from '../../downloadUi';
import { failureAction } from '../../failureActions';
import { resolveCapabilities } from '../../api';
import { FolderFileSelector } from '../FolderFileSelector';
import { isDriveFolder } from './driveFolder';
import { useDownloadComposer } from './useDownloadComposer';
import { SourceComposer } from './SourceComposer';
import { BasicDownloadOptions } from './BasicDownloadOptions';
import { EngineChoice } from './EngineChoice';
import { AdvancedDownloadOptions } from './AdvancedDownloadOptions';
import {
  resolveDestination,
  destinationProblem,
  networkProblem,
  optionNames,
  unusableOptions,
  buildNetworkPolicy,
  parseTrackers,
  type NetworkPolicyInputs,
} from './downloadPolicy';

export interface DownloadFormProps {
  onSubmit: (
    sources: string[],
    priority: JobPriority,
    categoryId?: string,
    destinationDir?: string,
    conflictPolicy?: FilenameConflictPolicy,
    networkPolicy?: JobNetworkPolicyOverride,
    seedingPolicy?: SeedingPolicy,
    trackers?: string[],
    /** The files of a shared folder that the sources belong to, in the same order. */
    files?: SharedFile[],
    /** The engine chosen for plain web links; without one, the settings decide. */
    engine?: DirectEngine,
  ) => Promise<AddDownloadsResult | void>;
  onUploadTorrent?: (
    file: File,
    priority: JobPriority,
    categoryId?: string,
    destinationDir?: string,
    networkPolicy?: JobNetworkPolicyOverride,
    seedingPolicy?: SeedingPolicy,
    trackers?: string[],
  ) => Promise<void>;
  disabled?: boolean;
  settings?: AppSettings | null;
  /** Changes when categories were added, changed or removed in the settings. */
  categoriesVersion?: number;
  onOpenSettings?: (section: SettingsSection) => void;
  /** Desktop only. Resolves to null when the user cancels. */
  onPickFolder?: (current: string) => Promise<string | null>;
  /** The link of a shared folder that was clicked in a browser. Its files are offered at once. */
  browserFolder?: string;
  onBrowserFolderDone?: () => void;
}

interface Problem {
  text: string;
  code?: string;
}

/** What happened to the links that were sent, when some of them were refused. */
interface PartialResult {
  added: number;
  failures: { source: string; message: string }[];
}

function toProblem(err: unknown, fallback: string): Problem {
  if (!(err instanceof Error)) return { text: fallback };
  return { text: errorText(err.message), code: (err as { code?: string }).code };
}

function ProblemText({ text, code, onOpenSettings }: Problem & Pick<DownloadFormProps, 'onOpenSettings'>) {
  const action = onOpenSettings && failureAction(text, code);
  return (
    <>
      <span>{text}</span>
      {action && (
        <button
          type="button"
          className="ml-2 rounded-md border border-border bg-surface-2 px-2 py-0.5 text-xs font-medium text-foreground hover:border-border-strong"
          onClick={() => onOpenSettings(action.section)}
        >
          {action.label}
        </button>
      )}
    </>
  );
}

export function DownloadForm({
  onSubmit,
  onUploadTorrent,
  disabled,
  settings,
  categoriesVersion,
  onOpenSettings,
  onPickFolder,
  browserFolder,
  onBrowserFolderDone,
}: DownloadFormProps) {
  const composer = useDownloadComposer(
    categoriesVersion,
    `${settings?.network?.directEngine} ${settings?.network?.torrentEngine}`,
  );
  const builtInTorrents = usesBuiltInTorrents(settings);
  const [isSubmitting, setIsSubmitting] = useState(false);
  const [problem, setProblem] = useState<Problem | null>(null);
  const [partialResult, setPartialResult] = useState<PartialResult | null>(null);
  const [openFolder, setOpenFolder] = useState<string | null>(null);
  const [blockedStart, setBlockedStart] = useState<'links' | 'torrent' | null>(null);

  // Single expanded toggle state for top-row chevron
  const optionsOpen = composer.showBasicOptions || composer.showAdvancedOptions;

  const handleToggleOptions = () => {
    if (optionsOpen) {
      composer.setShowBasicOptions(false);
      composer.setShowAdvancedOptions(false);
    } else {
      composer.setShowBasicOptions(true);
    }
  };

  const limits: NetworkPolicyInputs = {
    downloadLimitMiB: composer.downloadLimitMiB,
    uploadLimitMiB: composer.uploadLimitMiB,
  };
  const proxy: NetworkPolicyInputs = {
    proxyMode: composer.proxyMode,
    proxyProtocol: composer.proxyProtocol,
    proxyHost: composer.proxyHost,
    proxyPort: composer.proxyPort,
    proxyUsername: composer.proxyUsername,
    proxyPassword: composer.proxyPassword,
  };
  // What a torrent can use. qBittorrent has its own proxy setting.
  const torrentInputs = builtInTorrents ? { ...limits, ...proxy } : limits;
  const networkInputs: NetworkPolicyInputs = {
    ...limits,
    ...proxy,
    userAgent: composer.userAgent,
    headersRaw: composer.headersRaw,
    maxAttempts: composer.maxAttempts,
    retryWaitSeconds: composer.retryWaitSeconds,
    connectTimeoutSeconds: composer.connectTimeoutSeconds,
    requestTimeoutSeconds: composer.requestTimeoutSeconds,
    split: composer.split,
    maxConnectionsPerServer: composer.maxConnectionsPerServer,
    minSplitMiB: composer.minSplitMiB,
  };

  const wrongDestination = destinationProblem(
    composer.destinationMode,
    composer.selectedCategoryId,
    composer.customDestDir,
  );
  // Computed again with every change, so the message goes away as soon as the reason is gone.
  const blockedReason =
    blockedStart &&
    (wrongDestination ??
      (blockedStart === 'links'
        ? networkProblem(networkInputs, composer.capabilities, composer.sources.length)
        : networkProblem(torrentInputs, null, 1)));
  const unusable = unusableOptions(networkInputs, composer.capabilities);

  const startAttempt = () => {
    setProblem(null);
    setPartialResult(null);
    setBlockedStart(null);
  };

  const blockForDestination = (attempt: 'links' | 'torrent') => {
    composer.setShowBasicOptions(true);
    setBlockedStart(attempt);
  };

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    const { sources } = composer;
    if (disabled || isSubmitting || sources.length === 0) return;

    startAttempt();
    if (wrongDestination) {
      blockForDestination('links');
      return;
    }
    if (sources.length === 1 && isDriveFolder(sources[0])) {
      setOpenFolder(sources[0]);
      return;
    }
    await submit(sources);
  };

  // The dialog for a link in the box comes first.
  const shownFolder = openFolder ?? (isSubmitting ? undefined : browserFolder);

  const closeFolder = () => {
    if (openFolder) setOpenFolder(null);
    else onBrowserFolderDone?.();
  };

  const startFolder = (folder: string, files: SharedFile[]) => {
    const sources = files.map((file) => file.source);
    closeFolder();
    if (openFolder) {
      void submit(sources, files);
      return;
    }
    startAttempt();
    if (wrongDestination) {
      if (!composer.inputText.trim()) composer.setInputText(folder);
      blockForDestination('links');
      return;
    }
    void submit(sources, files, true);
  };

  /** @param keepBox the links are not from the box, so what the user typed there stays */
  const submit = async (sources: string[], files?: SharedFile[], keepBox = false) => {
    setIsSubmitting(true);
    try {
      let capabilities = composer.capabilities;
      if (composer.capabilitiesLoading && buildNetworkPolicy(networkInputs)) {
        // The options were entered for other links than these.
        capabilities = await resolveCapabilities(sources, composer.engine || undefined).catch(() => null);
      }
      if (networkProblem(networkInputs, capabilities, sources.length)) {
        composer.setShowAdvancedOptions(true);
        setBlockedStart('links');
        return;
      }

      const { categoryId, destinationDir } = resolveDestination(
        composer.destinationMode,
        composer.selectedCategoryId,
        composer.customDestDir,
      );
      const netPolicy = buildNetworkPolicy(
        {
          ...networkInputs,
          supportedCapabilities: {
            downloadLimit: capabilities?.downloadLimit?.supported,
            uploadLimit: capabilities?.uploadLimit?.supported,
            proxy: capabilities?.proxy?.supported,
            userAgent: capabilities?.userAgent?.supported,
            customHeaders: capabilities?.customHeaders?.supported,
            retryPolicy: capabilities?.retryPolicy?.supported,
            timeoutPolicy: capabilities?.timeoutPolicy?.supported,
            connections: capabilities?.connections?.supported,
          },
        },
        settings?.network,
      );

      const result = await onSubmit(
        sources,
        composer.priority,
        categoryId,
        destinationDir,
        composer.conflictPolicy || undefined,
        netPolicy,
        undefined,
        parseTrackers(composer.trackersRaw),
        files,
        composer.engine || undefined,
      );

      // By position: the same link can be in the list twice.
      const failures = [...(result?.failures ?? [])]
        .sort((a, b) => a.index - b.index)
        .map(({ index, source, message }) => ({ source: sources[index] ?? source, message: errorText(message) }));
      if (failures.length > 0 && sources.length === 1 && !keepBox) {
        setProblem({ text: failures[0].message });
        return;
      }
      if (failures.length > 0) setPartialResult({ added: sources.length - failures.length, failures });
      if (files && failures.length > 0) composer.setIsBatchMode(true); // the box shows the links of these files
      const refused = failures.map((f) => f.source);
      if (keepBox) {
        if (refused.length > 0) composer.setInputText((text) => [text.trim(), ...refused].filter(Boolean).join('\n'));
      } else {
        composer.setInputText(composer.isBatchMode || files ? refused.join('\n') : composer.otherLines);
        if (refused.length === 0) composer.setEngine(''); // it was chosen for these links only
      }
    } catch (err: unknown) {
      setProblem(toProblem(err, 'Failed to start download'));
    } finally {
      setIsSubmitting(false);
    }
  };

  const handleUploadTorrentFile = async (file: File) => {
    if (isSubmitting || !onUploadTorrent) return;

    startAttempt();
    if (wrongDestination) {
      blockForDestination('torrent');
      return;
    }
    if (networkProblem(torrentInputs, null, 1)) {
      composer.setShowAdvancedOptions(true);
      setBlockedStart('torrent');
      return;
    }
    if (!builtInTorrents && (composer.proxyMode === 'custom' || composer.proxyMode === 'system')) {
      composer.setProxyMode('');
      setProblem({
        text: 'Torrents use the proxy that is set in qBittorrent, not the one chosen here. The proxy choice was cleared. Add the file again to start it.',
      });
      return;
    }

    setIsSubmitting(true);
    try {
      const { categoryId, destinationDir } = resolveDestination(
        composer.destinationMode,
        composer.selectedCategoryId,
        composer.customDestDir,
      );

      await onUploadTorrent(
        file,
        composer.priority,
        categoryId,
        destinationDir,
        buildNetworkPolicy(torrentInputs),
        undefined,
        parseTrackers(composer.trackersRaw),
      );
    } catch (err: unknown) {
      setProblem(toProblem(err, 'Failed to upload torrent'));
    } finally {
      setIsSubmitting(false);
    }
  };

  const handleBrowse =
    onPickFolder &&
    (async () => {
      setProblem(null);
      try {
        const folder = await onPickFolder(composer.customDestDir);
        if (folder) composer.setCustomDestDir(folder);
      } catch (err: unknown) {
        setProblem(toProblem(err, 'The folder dialog could not be opened.'));
      }
    });

  // Links that the user removed or corrected are not listed any more. The same reason is written only once.
  const refusedLinks = new Map<string, string[]>();
  for (const { source, message } of partialResult?.failures ?? []) {
    if (!composer.sources.includes(source)) continue;
    refusedLinks.set(message, [...(refusedLinks.get(message) ?? []), source]);
  }

  return (
    <>
      <form
        onSubmit={handleSubmit}
        aria-label="Add downloads"
        className="rounded-lg border border-border bg-surface p-2"
      >
        <SourceComposer
          inputText={composer.isBatchMode ? composer.inputText : composer.firstLine}
          onInputTextChange={(text) =>
            composer.setInputText(composer.otherLines ? `${text}\n${composer.otherLines}` : text)
          }
          onPasteLines={(text) => {
            composer.setInputText(composer.otherLines ? `${text}\n${composer.otherLines}` : text);
            composer.setIsBatchMode(true);
          }}
          isBatchMode={composer.isBatchMode}
          expanded={optionsOpen}
          onToggleExpanded={handleToggleOptions}
          sourcesCount={composer.sources.length}
          onUploadTorrentFile={handleUploadTorrentFile}
          isSubmitting={isSubmitting}
          disabled={disabled}
        />

        {composer.otherLines && (
          <p className="mt-2 text-xs text-muted-foreground">
            Only the link in the box is started.{' '}
            <button type="button" className="text-foreground underline" onClick={() => composer.setIsBatchMode(true)}>
              Show all links
            </button>
          </p>
        )}

        {(blockedReason || problem) && (
          <div className="mt-2 text-xs font-medium text-destructive" role="alert">
            {blockedReason ? blockedReason : problem && <ProblemText {...problem} onOpenSettings={onOpenSettings} />}
          </div>
        )}

        {!blockedReason && composer.sources.length === 1 && unusable.length > 0 && (
          <p className="mt-2 text-xs text-muted-foreground">Not used for this link: {optionNames(unusable)}.</p>
        )}

        {partialResult && refusedLinks.size > 0 && (
          <div className="mt-2 text-xs" role="alert">
            <p className="font-medium text-destructive">
              {partialResult.added} added, {partialResult.failures.length} not added. The links below are still here.
            </p>
            <ul className="scrollbar-thin mt-1 max-h-48 space-y-1.5 overflow-y-auto">
              {[...refusedLinks].map(([message, links]) => (
                <li key={message}>
                  <ProblemText text={message} onOpenSettings={onOpenSettings} />
                  <ul className="mt-0.5 font-mono text-muted-foreground">
                    {links.map((link, index) => (
                      <li key={index} className="break-all">
                        {hideCredentials(link)}
                      </li>
                    ))}
                  </ul>
                </li>
              ))}
            </ul>
          </div>
        )}

        {/* Expanded options panel */}
        {optionsOpen && (
          <div className="mt-3 border-t border-border pt-3 space-y-3">
            {/* Mode switch & Batch status */}
            <div className="flex flex-wrap items-center justify-between gap-2 rounded-lg bg-surface-2/60 p-1.5 border border-border/60">
              <div className="flex items-center gap-1">
                <button
                  type="button"
                  className={`flex items-center gap-1.5 rounded-md px-2.5 py-1 text-xs font-medium transition-colors ${
                    !composer.isBatchMode
                      ? 'bg-surface text-foreground shadow-sm'
                      : 'text-muted-foreground hover:text-foreground'
                  }`}
                  onClick={composer.showSingleMode}
                >
                  <SlidersHorizontal className="size-3.5" />
                  Single URL
                </button>
                <button
                  type="button"
                  className={`flex items-center gap-1.5 rounded-md px-2.5 py-1 text-xs font-medium transition-colors ${
                    composer.isBatchMode
                      ? 'bg-surface text-foreground shadow-sm'
                      : 'text-muted-foreground hover:text-foreground'
                  }`}
                  title="Switch to batch mode"
                  onClick={() => composer.setIsBatchMode(true)}
                >
                  <Layers className="size-3.5" />
                  Batch mode
                </button>
              </div>

              {composer.isBatchMode && (
                <div className="text-xs text-muted-foreground px-2">
                  <span className="num">
                    {composer.sources.length} {composer.sources.length === 1 ? 'link' : 'links'}
                  </span>
                </div>
              )}
            </div>

            <BasicDownloadOptions
              priority={composer.priority}
              onPriorityChange={composer.setPriority}
              destinationMode={composer.destinationMode}
              onDestinationModeChange={composer.setDestinationMode}
              categories={composer.categories}
              selectedCategoryId={composer.selectedCategoryId}
              onCategoryChange={composer.setSelectedCategoryId}
              customDestDir={composer.customDestDir}
              onCustomDestDirChange={composer.setCustomDestDir}
              onBrowse={handleBrowse}
              conflictPolicy={composer.conflictPolicy}
              onConflictPolicyChange={composer.setConflictPolicy}
              defaultConflictPolicy={settings?.storage?.defaultConflictPolicy}
              disabled={disabled || isSubmitting}
            />

            {composer.capabilities && Boolean(composer.capabilities.directLinks) && (
              <EngineChoice
                engine={composer.engine || directEngineInUse(settings)}
                onEngineChange={composer.setEngine}
                directLinks={composer.capabilities.directLinks ?? 0}
                linkCount={composer.sources.length}
                windowsProxy={(composer.proxyMode || settings?.network?.proxy.mode) === 'system'}
                disabled={disabled || isSubmitting}
              />
            )}

            <div className="pt-1 flex justify-end">
              <button
                type="button"
                className="flex items-center gap-1.5 text-xs text-muted-foreground hover:text-foreground"
                aria-expanded={composer.showAdvancedOptions}
                aria-label={composer.showAdvancedOptions ? 'Hide advanced options' : 'Show advanced options'}
                onClick={() => composer.setShowAdvancedOptions((prev) => !prev)}
              >
                <Settings2 className="size-3.5" />
                <span>{composer.showAdvancedOptions ? 'Hide advanced options' : 'Advanced options'}</span>
              </button>
            </div>

            {composer.showAdvancedOptions && (
              <AdvancedDownloadOptions
                capabilities={composer.capabilities}
                settings={settings}
                loading={composer.capabilitiesLoading}
                hasLinks={composer.sources.length > 0}
                unusable={unusable}
                downloadLimitMiB={composer.downloadLimitMiB}
                onDownloadLimitChange={composer.setDownloadLimitMiB}
                uploadLimitMiB={composer.uploadLimitMiB}
                onUploadLimitChange={composer.setUploadLimitMiB}
                proxyMode={composer.proxyMode}
                onProxyModeChange={composer.setProxyMode}
                proxyProtocol={composer.proxyProtocol}
                onProxyProtocolChange={composer.setProxyProtocol}
                proxyHost={composer.proxyHost}
                onProxyHostChange={composer.setProxyHost}
                proxyPort={composer.proxyPort}
                onProxyPortChange={composer.setProxyPort}
                proxyUsername={composer.proxyUsername}
                onProxyUsernameChange={composer.setProxyUsername}
                proxyPassword={composer.proxyPassword}
                onProxyPasswordChange={composer.setProxyPassword}
                userAgent={composer.userAgent}
                onUserAgentChange={composer.setUserAgent}
                headersRaw={composer.headersRaw}
                onHeadersRawChange={composer.setHeadersRaw}
                maxAttempts={composer.maxAttempts}
                onMaxAttemptsChange={composer.setMaxAttempts}
                retryWaitSeconds={composer.retryWaitSeconds}
                onRetryWaitSecondsChange={composer.setRetryWaitSeconds}
                connectTimeoutSeconds={composer.connectTimeoutSeconds}
                onConnectTimeoutSecondsChange={composer.setConnectTimeoutSeconds}
                requestTimeoutSeconds={composer.requestTimeoutSeconds}
                onRequestTimeoutSecondsChange={composer.setRequestTimeoutSeconds}
                split={composer.split}
                onSplitChange={composer.setSplit}
                maxConnectionsPerServer={composer.maxConnectionsPerServer}
                onMaxConnectionsPerServerChange={composer.setMaxConnectionsPerServer}
                minSplitMiB={composer.minSplitMiB}
                onMinSplitMiBChange={composer.setMinSplitMiB}
                trackersRaw={composer.trackersRaw}
                onTrackersRawChange={composer.setTrackersRaw}
                disabled={disabled || isSubmitting}
              />
            )}
          </div>
        )}
      </form>
      {shownFolder && (
        <FolderFileSelector
          key={shownFolder}
          source={shownFolder}
          onClose={closeFolder}
          onStart={(files) => startFolder(shownFolder, files)}
        />
      )}
    </>
  );
}
