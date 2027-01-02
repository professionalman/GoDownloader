import type {
  Job,
  JobPriority,
  BatchInput,
  ChecksumResult,
  SharedFolder,
  DirectEngine,
  CreateBatchResponse,
  BulkAction,
  BulkActionResponse,
  QueueSnapshot,
  AppSettings,
  UpdateSettingsPayload,
  TorrentFile,
  TorrentFileSelection,
  Category,
  CreateCategoryPayload,
  UpdateCategoryPayload,
  FilenameConflictPolicy,
  JobNetworkPolicyOverride,
  SeedingPolicy,
  JobCapabilities,
  TrackerSource,
  MediaAuthSettings,
  UpdateMediaAuthPayload,
  SubtitleOptions,
  SyncSnapshot,
  RecoverySummary,
  RecoveryIssue,
  RecoveryIssueKind,
  MediaDependencyStatus,
  ManagedComponent,
  ManagedComponentResult,
  YtdlpToolStatus,
  ToolAcquisitionResult,
  ToolUpdateCheck,
} from './types';
import {
  ApiResponseError,
  getBackendClient,
  setBackendClient,
  resetBackendClient,
  type BackendClient,
  type EventSubscription,
  type EventSubscribeOptions,
  type DesktopPreferences,
  type ShutdownPlan,
  type SupportBundleExportResult,
  type AppUpdateStatus,
  type BrowserSettings,
} from './transport';

export {
  ApiResponseError,
  getBackendClient,
  setBackendClient,
  resetBackendClient,
};
export type {
  BackendClient,
  EventSubscription,
  EventSubscribeOptions,
  DesktopPreferences,
  ShutdownPlan,
  SupportBundleExportResult,
  AppUpdateStatus,
  BrowserSettings,
  RecoverySummary,
  RecoveryIssue,
  RecoveryIssueKind,
};

// ----------------------------------------------------------------------------
// Jobs Domain Facade
// ----------------------------------------------------------------------------

export async function createJob(
  source: string,
  priority: JobPriority = 'normal',
  categoryId?: string,
  destinationDir?: string,
  conflictPolicy?: FilenameConflictPolicy,
  networkPolicy?: JobNetworkPolicyOverride,
  seedingPolicy?: SeedingPolicy,
  trackers?: string[],
  engine?: DirectEngine
): Promise<Job> {
  return getBackendClient().jobs.createJob(
    source,
    priority,
    categoryId,
    destinationDir,
    conflictPolicy,
    networkPolicy,
    seedingPolicy,
    trackers,
    engine
  );
}

export async function createBatchJobs(
  inputs: BatchInput[]
): Promise<CreateBatchResponse> {
  return getBackendClient().jobs.createBatchJobs(inputs);
}

export async function bulkAction(
  action: BulkAction,
  jobIds: string[]
): Promise<BulkActionResponse> {
  return getBackendClient().jobs.bulkAction(action, jobIds);
}

export async function setJobPriority(jobId: string, priority: JobPriority): Promise<Job> {
  return getBackendClient().jobs.setJobPriority(jobId, priority);
}

export async function getJobs(): Promise<Job[]> {
  return getBackendClient().jobs.getJobs();
}

export async function getRecoverySummary(): Promise<RecoverySummary> {
  return getBackendClient().jobs.getRecoverySummary();
}

export async function getJob(id: string): Promise<Job> {
  return getBackendClient().jobs.getJob(id);
}

export async function pauseJob(id: string): Promise<Job> {
  return getBackendClient().jobs.pauseJob(id);
}

export async function resumeJob(id: string): Promise<Job> {
  return getBackendClient().jobs.resumeJob(id);
}

export async function retryJob(id: string): Promise<Job> {
  return getBackendClient().jobs.retryJob(id);
}

export async function replaceJobLink(id: string, link: string): Promise<Job> {
  return getBackendClient().jobs.replaceJobLink(id, link);
}

export async function compareJobChecksum(id: string, text: string, signal: AbortSignal): Promise<ChecksumResult> {
  return getBackendClient().jobs.compareJobChecksum(id, text, signal);
}

export async function cancelJob(id: string): Promise<Job> {
  return getBackendClient().jobs.cancelJob(id);
}

export async function deleteJob(id: string, deleteFiles: boolean): Promise<void> {
  return getBackendClient().jobs.deleteJob(id, deleteFiles);
}

export async function selectFormat(
  jobId: string,
  formatId: string,
  subtitleOptions?: SubtitleOptions
): Promise<Job> {
  return getBackendClient().jobs.selectFormat(jobId, formatId, subtitleOptions);
}

export async function openFolder(): Promise<void> {
  return getBackendClient().jobs.openFolder();
}

export async function uploadTorrent(
  file: File,
  priority?: JobPriority,
  categoryId?: string,
  destinationDir?: string,
  networkPolicy?: JobNetworkPolicyOverride,
  seedingPolicy?: SeedingPolicy,
  trackers?: string[]
): Promise<Job> {
  return getBackendClient().jobs.uploadTorrent(
    file,
    priority,
    categoryId,
    destinationDir,
    networkPolicy,
    seedingPolicy,
    trackers
  );
}

export async function getTorrentFiles(jobId: string): Promise<TorrentFile[]> {
  return getBackendClient().jobs.getTorrentFiles(jobId);
}

export async function startTorrent(
  jobId: string,
  files: TorrentFileSelection[],
  seedingPolicy: SeedingPolicy
): Promise<Job> {
  return getBackendClient().jobs.startTorrent(jobId, files, seedingPolicy);
}

export async function stopSeeding(jobId: string): Promise<Job> {
  return getBackendClient().jobs.stopSeeding(jobId);
}

export async function getCapabilities(): Promise<{ profiles: Record<string, JobCapabilities> }> {
  return getBackendClient().jobs.getCapabilities();
}

export async function listSharedFolder(source: string): Promise<SharedFolder> {
  return getBackendClient().jobs.listSharedFolder(source);
}

export async function resolveCapabilities(source: string | string[], engine?: DirectEngine): Promise<JobCapabilities> {
  return getBackendClient().jobs.resolveCapabilities(source, engine);
}

export async function getJobCapabilities(jobId: string): Promise<JobCapabilities> {
  return getBackendClient().jobs.getJobCapabilities(jobId);
}

export async function updateJobNetwork(
  jobId: string,
  limits: { downloadLimitBytesPerSecond?: number; uploadLimitBytesPerSecond?: number }
): Promise<Job> {
  return getBackendClient().jobs.updateJobNetwork(jobId, limits);
}

export async function addTorrentTrackers(
  jobId: string,
  trackers: string[]
): Promise<{ trackers: { url: string }[] }> {
  return getBackendClient().jobs.addTorrentTrackers(jobId, trackers);
}

export async function updateSeedingPolicy(jobId: string, policy: SeedingPolicy): Promise<Job> {
  return getBackendClient().jobs.updateSeedingPolicy(jobId, policy);
}

// ----------------------------------------------------------------------------
// Queue Domain Facade
// ----------------------------------------------------------------------------

export async function getQueueSnapshot(): Promise<QueueSnapshot> {
  return getBackendClient().queue.getSnapshot();
}

export async function reorderQueue(priority: JobPriority, jobIds: string[]): Promise<void> {
  return getBackendClient().queue.reorder(priority, jobIds);
}

// ----------------------------------------------------------------------------
// Settings Domain Facade
// ----------------------------------------------------------------------------

export async function getSettings(): Promise<AppSettings> {
  return getBackendClient().settings.getSettings();
}

export async function updateSettings(payload: UpdateSettingsPayload): Promise<AppSettings> {
  return getBackendClient().settings.updateSettings(payload);
}

// ----------------------------------------------------------------------------
// Categories Domain Facade
// ----------------------------------------------------------------------------

export async function getCategories(): Promise<Category[]> {
  return getBackendClient().categories.getCategories();
}

export async function createCategory(payload: CreateCategoryPayload): Promise<Category> {
  return getBackendClient().categories.createCategory(payload);
}

export async function updateCategory(id: string, payload: UpdateCategoryPayload): Promise<Category> {
  return getBackendClient().categories.updateCategory(id, payload);
}

export async function deleteCategory(id: string): Promise<void> {
  return getBackendClient().categories.deleteCategory(id);
}

// ----------------------------------------------------------------------------
// Trackers Domain Facade
// ----------------------------------------------------------------------------

export async function getTrackerSources(): Promise<TrackerSource[]> {
  return getBackendClient().tracker.getSources();
}

export async function createTrackerSource(
  input: Omit<TrackerSource, 'id' | 'trackerCount' | 'lastCheckedAt' | 'lastSuccessAt' | 'lastError'>
): Promise<TrackerSource> {
  return getBackendClient().tracker.createSource(input);
}

export async function updateTrackerSource(
  id: string,
  input: { name: string; url: string; enabled: boolean; refreshIntervalSeconds: number }
): Promise<TrackerSource> {
  return getBackendClient().tracker.updateSource(id, input);
}

export async function deleteTrackerSource(id: string): Promise<void> {
  return getBackendClient().tracker.deleteSource(id);
}

export async function refreshTrackerSource(id: string): Promise<TrackerSource> {
  return getBackendClient().tracker.refreshSource(id);
}

export async function refreshAllTrackerSources(): Promise<{ failureCount: number }> {
  return getBackendClient().tracker.refreshAllSources();
}

// ----------------------------------------------------------------------------
// Media Auth Domain Facade
// ----------------------------------------------------------------------------

export async function getMediaAuth(): Promise<MediaAuthSettings> {
  return getBackendClient().mediaAuth.getSettings();
}

export async function updateMediaAuth(payload: UpdateMediaAuthPayload): Promise<MediaAuthSettings> {
  return getBackendClient().mediaAuth.updateSettings(payload);
}

export async function importMediaCookies(file: File): Promise<MediaAuthSettings> {
  return getBackendClient().mediaAuth.importCookies(file);
}

export async function deleteMediaCookies(): Promise<MediaAuthSettings> {
  return getBackendClient().mediaAuth.deleteCookies();
}

// ----------------------------------------------------------------------------
// StateSync & Events Domain Facade
// ----------------------------------------------------------------------------

export async function getSyncSnapshot(): Promise<SyncSnapshot> {
  return getBackendClient().sync.getSnapshot();
}

/**
 * Transport-neutral event subscription hook.
 */
export function subscribeEvents(options: EventSubscribeOptions): EventSubscription {
  return getBackendClient().sync.subscribeEvents(options);
}

// ----------------------------------------------------------------------------
// Managed Tools Domain Facade
// ----------------------------------------------------------------------------

function toolsOps() {
  const ops = getBackendClient().tools;
  if (!ops) {
    throw new Error('Managed tool operations are not available in this mode.');
  }
  return ops;
}

export function hasManagedToolSupport(): boolean {
  return Boolean(getBackendClient().tools);
}

export async function getYtdlpToolStatus(): Promise<YtdlpToolStatus> {
  return toolsOps().getYtdlpStatus();
}

export async function getMediaDependencyStatus(): Promise<MediaDependencyStatus> {
  return toolsOps().getMediaDependencies();
}

export async function installMediaComponent(name: ManagedComponent): Promise<ManagedComponentResult> {
  return toolsOps().installComponent(name);
}

export async function installYtdlp(): Promise<ToolAcquisitionResult> {
  return toolsOps().installYtdlp();
}

export async function updateYtdlp(): Promise<ToolAcquisitionResult> {
  return toolsOps().updateYtdlp();
}

export async function checkYtdlpUpdate(): Promise<ToolUpdateCheck> {
  return toolsOps().checkYtdlpUpdate();
}

// ----------------------------------------------------------------------------
// Application Updates Domain Facade (desktop only)
// ----------------------------------------------------------------------------

function appUpdateOps() {
  const ops = getBackendClient().appUpdates;
  if (!ops) {
    throw new Error('Application updates are not available in this mode.');
  }
  return ops;
}

export function hasAppUpdates(): boolean {
  return Boolean(getBackendClient().appUpdates);
}

export async function getAppUpdateStatus(): Promise<AppUpdateStatus> {
  return appUpdateOps().getStatus();
}

export async function checkAppUpdate(): Promise<AppUpdateStatus> {
  return appUpdateOps().check();
}

export async function downloadAppUpdate(): Promise<AppUpdateStatus> {
  return appUpdateOps().download();
}

export async function installAppUpdate(): Promise<void> {
  return appUpdateOps().install();
}

// ----------------------------------------------------------------------------
// Folders and Files Domain Facade (desktop only)
// ----------------------------------------------------------------------------

function desktopFileOps() {
  const ops = getBackendClient().desktopFiles;
  if (!ops) {
    throw new Error('Folders cannot be opened from the browser.');
  }
  return ops;
}

export function hasDesktopFiles(): boolean {
  return Boolean(getBackendClient().desktopFiles);
}

/** Resolves to null when the user cancels. */
export async function pickFolder(current: string): Promise<string | null> {
  return desktopFileOps().pickFolder(current);
}

export async function showJobFile(jobId: string): Promise<void> {
  return desktopFileOps().showJobFile(jobId);
}

// ----------------------------------------------------------------------------
// Browser Extension Domain Facade (desktop only)
// ----------------------------------------------------------------------------

function browserOps() {
  const ops = getBackendClient().browsers;
  if (!ops) {
    throw new Error('Browsers cannot be connected in this mode.');
  }
  return ops;
}

/** Calls back with the link of each shared folder that was clicked in a browser. Returns how to stop. */
export function onFolderLink(listener: (link: string) => void): () => void {
  return getBackendClient().browsers?.onFolderLink(listener) ?? (() => {});
}

export function hasBrowserConnections(): boolean {
  return Boolean(getBackendClient().browsers);
}

export async function getBrowserSettings(): Promise<BrowserSettings> {
  return browserOps().getSettings();
}

export async function setBrowserConnected(id: string, connected: boolean): Promise<BrowserSettings> {
  return browserOps().setConnected(id, connected);
}

export async function openExtensionFolder(): Promise<void> {
  return browserOps().openExtensionFolder();
}

// ----------------------------------------------------------------------------
// Desktop Preferences Domain Facade
// ----------------------------------------------------------------------------

export async function getDesktopPreferences(): Promise<DesktopPreferences | null> {
  const ops = getBackendClient().desktopPreferences;
  return ops ? ops.getPreferences() : null;
}

export async function setCloseToTray(enabled: boolean): Promise<DesktopPreferences | null> {
  const ops = getBackendClient().desktopPreferences;
  return ops ? ops.setCloseToTray(enabled) : null;
}

export async function setAutostart(enabled: boolean): Promise<DesktopPreferences | null> {
  const ops = getBackendClient().desktopPreferences;
  return ops ? ops.setAutostart(enabled) : null;
}

export async function setKeepAwake(enabled: boolean): Promise<DesktopPreferences | null> {
  const ops = getBackendClient().desktopPreferences;
  return ops ? ops.setKeepAwake(enabled) : null;
}

export async function setNotifications(enabled: boolean): Promise<DesktopPreferences | null> {
  const ops = getBackendClient().desktopPreferences;
  return ops ? ops.setNotifications(enabled) : null;
}

// ----------------------------------------------------------------------------
// Shutdown Domain Facade (desktop only)
// ----------------------------------------------------------------------------

function shutdownOps() {
  const ops = getBackendClient().shutdown;
  if (!ops) {
    throw new Error('The PC cannot be shut down from the browser.');
  }
  return ops;
}

export function hasShutdown(): boolean {
  return Boolean(getBackendClient().shutdown);
}

/** Resolves to null in the browser version. */
export async function getShutdownPlan(): Promise<ShutdownPlan | null> {
  return getBackendClient().shutdown?.getPlan() ?? null;
}

export async function setShutdownPlan(enabled: boolean): Promise<ShutdownPlan | null> {
  return shutdownOps().setPlan(enabled);
}

export async function shutDownNow(): Promise<void> {
  return shutdownOps().shutDownNow();
}

/** Calls back when the plan has to be read again. Returns how to stop. */
export function onShutdownPlanChanged(listener: () => void): () => void {
  return getBackendClient().shutdown?.onPlanChanged(listener) ?? (() => {});
}

// ----------------------------------------------------------------------------
// Support Bundle Domain Facade
// ----------------------------------------------------------------------------

export function hasSupportBundle(): boolean {
  return Boolean(getBackendClient().supportBundle);
}

/**
 * Version of the running application build, as embedded in the executable. Returns null when the backend cannot
 * report one (for example the browser/HTTP mode) or the call fails, so callers show no version instead of a guess.
 */
export async function getAppVersion(): Promise<string | null> {
  try {
    const ops = getBackendClient().appInfo;
    if (!ops) return null;
    const version = (await ops.getVersion())?.trim();
    return version || null;
  } catch {
    return null;
  }
}

export async function exportSupportBundle(): Promise<SupportBundleExportResult | null> {
  const ops = getBackendClient().supportBundle;
  return ops ? ops.exportBundle() : null;
}

