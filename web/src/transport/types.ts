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
  MediaDependencyStatus,
  ManagedComponent,
  ManagedComponentResult,
  YtdlpToolStatus,
  ToolAcquisitionResult,
  ToolUpdateCheck,
  SubtitleOptions,
  TorrentFile,
  TorrentFileSelection,
  SyncSnapshot,
  RecoverySummary,
} from '../types';

/** Error class that carries the backend error code alongside the message. */
export class ApiResponseError extends Error {
  public readonly code: string;
  constructor(code: string, message: string) {
    super(message);
    this.name = 'ApiResponseError';
    this.code = code;
  }
}

/** Subscription handle returned by subscribeEvents, supporting clean disposal. */
export interface EventSubscription {
  close(): void;
}

/** Options for subscribing to application domain events. */
export interface EventSubscribeOptions {
  onEvent: (eventType: string, job: Job, seq?: number) => void;
  onSyncRequired?: (payload: { cursor: number; reason: string }) => void;
  getCursor?: () => number | undefined;
  onConnected?: () => void;
  onError?: (err?: unknown) => void;
}

/** Domain: Jobs and transfers */
export interface JobsOperations {
  getJobs(): Promise<Job[]>;
  getJob(id: string): Promise<Job>;
  createJob(
    source: string,
    priority?: JobPriority,
    categoryId?: string,
    destinationDir?: string,
    conflictPolicy?: FilenameConflictPolicy,
    networkPolicy?: JobNetworkPolicyOverride,
    seedingPolicy?: SeedingPolicy,
    trackers?: string[],
    engine?: DirectEngine
  ): Promise<Job>;
  createBatchJobs(
    inputs: BatchInput[]
  ): Promise<CreateBatchResponse>;
  pauseJob(id: string): Promise<Job>;
  resumeJob(id: string): Promise<Job>;
  retryJob(id: string): Promise<Job>;
  /** Gives a paused or failed download another link to the same file and lets it continue. */
  replaceJobLink(id: string, link: string): Promise<Job>;
  /** Compares a finished file with a checksum. A large file takes a while; signal stops it. */
  compareJobChecksum(id: string, text: string, signal: AbortSignal): Promise<ChecksumResult>;
  cancelJob(id: string): Promise<Job>;
  deleteJob(id: string, deleteFiles: boolean): Promise<void>;
  bulkAction(
    action: BulkAction,
    jobIds: string[]
  ): Promise<BulkActionResponse>;
  setJobPriority(jobId: string, priority: JobPriority): Promise<Job>;
  selectFormat(
    jobId: string,
    formatId: string,
    subtitleOptions?: SubtitleOptions
  ): Promise<Job>;
  uploadTorrent(
    file: File,
    priority?: JobPriority,
    categoryId?: string,
    destinationDir?: string,
    networkPolicy?: JobNetworkPolicyOverride,
    seedingPolicy?: SeedingPolicy,
    trackers?: string[]
  ): Promise<Job>;
  getTorrentFiles(jobId: string): Promise<TorrentFile[]>;
  startTorrent(
    jobId: string,
    files: TorrentFileSelection[],
    seedingPolicy: SeedingPolicy
  ): Promise<Job>;
  stopSeeding(jobId: string): Promise<Job>;
  getCapabilities(): Promise<{ profiles: Record<string, JobCapabilities> }>;
  listSharedFolder(source: string): Promise<SharedFolder>;
  resolveCapabilities(source: string | string[], engine?: DirectEngine): Promise<JobCapabilities>;
  getJobCapabilities(jobId: string): Promise<JobCapabilities>;
  updateJobNetwork(
    jobId: string,
    limits: { downloadLimitBytesPerSecond?: number; uploadLimitBytesPerSecond?: number }
  ): Promise<Job>;
  addTorrentTrackers(
    jobId: string,
    trackers: string[]
  ): Promise<{ trackers: { url: string }[] }>;
  updateSeedingPolicy(jobId: string, policy: SeedingPolicy): Promise<Job>;
  openFolder(): Promise<void>;
  getRecoverySummary(): Promise<RecoverySummary>;
}

/** Domain: Queue management and scheduling */
export interface QueueOperations {
  getSnapshot(): Promise<QueueSnapshot>;
  reorder(priority: JobPriority, jobIds: string[]): Promise<void>;
}

/** Domain: Application settings */
export interface SettingsOperations {
  getSettings(): Promise<AppSettings>;
  updateSettings(payload: UpdateSettingsPayload): Promise<AppSettings>;
}

/** Domain: Categories */
export interface CategoriesOperations {
  getCategories(): Promise<Category[]>;
  createCategory(payload: CreateCategoryPayload): Promise<Category>;
  updateCategory(id: string, payload: UpdateCategoryPayload): Promise<Category>;
  deleteCategory(id: string): Promise<void>;
}

/** Domain: Torrent tracker sources */
export interface TrackerOperations {
  getSources(): Promise<TrackerSource[]>;
  createSource(
    input: Omit<TrackerSource, 'id' | 'trackerCount' | 'lastCheckedAt' | 'lastSuccessAt' | 'lastError'>
  ): Promise<TrackerSource>;
  updateSource(
    id: string,
    input: { name: string; url: string; enabled: boolean; refreshIntervalSeconds: number }
  ): Promise<TrackerSource>;
  deleteSource(id: string): Promise<void>;
  refreshSource(id: string): Promise<TrackerSource>;
  refreshAllSources(): Promise<{ failureCount: number }>;
}

/** Domain: Media authentication & cookies */
export interface MediaAuthOperations {
  getSettings(): Promise<MediaAuthSettings>;
  updateSettings(payload: UpdateMediaAuthPayload): Promise<MediaAuthSettings>;
  importCookies(file: File): Promise<MediaAuthSettings>;
  deleteCookies(): Promise<MediaAuthSettings>;
}

/** Domain: Managed yt-dlp. Operations take no URLs, keys, checksums, or paths. */
export interface ToolsOperations {
  getYtdlpStatus(): Promise<YtdlpToolStatus>;
  installYtdlp(): Promise<ToolAcquisitionResult>;
  updateYtdlp(): Promise<ToolAcquisitionResult>;
  checkYtdlpUpdate(): Promise<ToolUpdateCheck>;
  getMediaDependencies(): Promise<MediaDependencyStatus>;
  /** Downloads, verifies and activates the latest FFmpeg or Deno from its pinned source (used after a restart). */
  installComponent(name: ManagedComponent): Promise<ManagedComponentResult>;
}

/** Domain: State synchronization & live event subscription */
export interface SyncOperations {
  getSnapshot(): Promise<SyncSnapshot>;
  subscribeEvents(options: EventSubscribeOptions): EventSubscription;
}

/** Domain: folders and files on this PC (desktop only) */
export interface DesktopFileOperations {
  /** Shows the Windows folder dialog. Resolves to null when the user cancels. */
  pickFolder(current: string): Promise<string | null>;
  /** Opens the folder of a download with the finished file selected. */
  showJobFile(jobId: string): Promise<void>;
}

/** User-configurable desktop lifecycle preferences */
export interface DesktopPreferences {
  closeToTray: boolean;
  autostartEnabled: boolean;
  /** The PC does not go to sleep while something is downloaded. */
  keepAwake: boolean;
  /** Windows tells how downloads ended while the window is not in front. */
  notifications: boolean;
}

/** Domain: Desktop OS and lifecycle preferences */
export interface DesktopPreferencesOperations {
  getPreferences(): Promise<DesktopPreferences>;
  setCloseToTray(enabled: boolean): Promise<DesktopPreferences>;
  setAutostart(enabled: boolean): Promise<DesktopPreferences>;
  setKeepAwake(enabled: boolean): Promise<DesktopPreferences>;
  setNotifications(enabled: boolean): Promise<DesktopPreferences>;
}

/** Whether the PC is shut down when all downloads are finished. */
export interface ShutdownPlan {
  enabled: boolean;
  /** More than 0 when everything is finished: the PC is shut down in this many seconds. */
  secondsLeft: number;
  /** Why the PC could not be shut down. */
  problem?: string;
}

/** Domain: shutting the PC down when everything is finished (desktop only) */
export interface ShutdownOperations {
  getPlan(): Promise<ShutdownPlan | null>;
  setPlan(enabled: boolean): Promise<ShutdownPlan | null>;
  shutDownNow(): Promise<void>;
  /** Calls back when the plan has to be read again. Returns how to stop. */
  onPlanChanged(listener: () => void): () => void;
}

/** Result of diagnostic support bundle export operation */
export interface SupportBundleExportResult {
  status: 'saved' | 'cancelled' | string;
  fileName?: string;
}

/** Domain: Diagnostic support bundle generation */
export interface SupportBundleOperations {
  exportBundle(): Promise<SupportBundleExportResult>;
}

/** Domain: identity of the running application build */
export interface AppInfoOperations {
  /** Version embedded in the running executable (for example "0.9.1"; "(devel)" for development builds). */
  getVersion(): Promise<string>;
}

/** Complete transport-neutral client interface */
export interface BackendClient {
  readonly jobs: JobsOperations;
  readonly queue: QueueOperations;
  readonly settings: SettingsOperations;
  readonly categories: CategoriesOperations;
  readonly tracker: TrackerOperations;
  readonly mediaAuth: MediaAuthOperations;
  readonly sync: SyncOperations;
  readonly tools?: ToolsOperations;
  readonly desktopFiles?: DesktopFileOperations;
  readonly desktopPreferences?: DesktopPreferencesOperations;
  readonly shutdown?: ShutdownOperations;
  readonly supportBundle?: SupportBundleOperations;
  readonly appInfo?: AppInfoOperations;
  readonly appUpdates?: AppUpdateOperations;
  readonly browsers?: BrowserOperations;
}

/** Which browsers may pass downloads on, and the folder of the extension they need for it. */
export interface BrowserSettings {
  browsers: { id: string; name: string; connected: boolean }[];
  extensionFolder: string;
  /** What keeps all downloads in the browser at the moment, '' for nothing (job.Obstacle… in the Go code). */
  obstacle?: string;
}

/** Domain: the browser extension (desktop only) */
export interface BrowserOperations {
  getSettings(): Promise<BrowserSettings>;
  setConnected(id: string, connected: boolean): Promise<BrowserSettings>;
  openExtensionFolder(): Promise<void>;
  /** Calls back with the link of each shared folder that was clicked in a browser. Returns how to stop. */
  onFolderLink(listener: (link: string) => void): () => void;
}

/** Result of the last installed (or rolled back) update. */
export interface AppUpdateResult {
  from: string;
  to: string;
  outcome: 'updated' | 'rolled_back' | 'failed';
  reason?: string;
  at: string;
}

/** Self-update state of the desktop application. */
export interface AppUpdateStatus {
  state: 'unsupported' | 'idle' | 'checking' | 'up_to_date' | 'available' | 'downloading' | 'ready' | 'installing' | 'error';
  currentVersion: string;
  availableVersion?: string;
  notes?: string;
  /** In the states available and ready: the last attempt to download or install failed. */
  error?: string;
  downloaded?: number;
  total?: number;
  lastChecked?: string;
  lastResult?: AppUpdateResult;
  reason?: string;
}

/** Domain: application self-update (desktop only). Updates are signed releases on GitHub; installing needs a click. */
export interface AppUpdateOperations {
  getStatus(): Promise<AppUpdateStatus>;
  check(): Promise<AppUpdateStatus>;
  download(): Promise<AppUpdateStatus>;
  install(): Promise<void>;
}
