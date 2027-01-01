export type JobStatus = 'queued' | 'downloading' | 'paused' | 'completed' | 'failed' | 'cancelled' | 'analyzing' | 'processing' | 'awaiting_selection' | 'seeding';

export type JobPriority = 'low' | 'normal' | 'high';
/**
 * 'delete' takes finished, failed and cancelled downloads off the list; their files stay. 'run_now' moves a waiting
 * download to the front of the queue and lets it ignore the download times.
 */
export type BulkAction = 'pause' | 'resume' | 'cancel' | 'retry' | 'delete' | 'run_now';

export type FilenameConflictPolicy = 'rename' | 'overwrite' | 'fail' | 'engine_managed';
export type ProxyMode = 'disabled' | 'system' | 'custom';
export type ProxyProtocol = 'http' | 'https' | 'socks5';
export type SeedingMode = 'none' | 'unlimited' | 'ratio' | 'duration' | 'ratio_or_duration';

export interface ProxyPolicy {
  mode: ProxyMode;
  protocol?: ProxyProtocol;
  host?: string;
  port?: number;
  username?: string;
  hasPassword?: boolean;
  secretSource?: string;
  noProxy?: string[];
}

export interface HTTPHeaderPolicy {
  name: string;
  value?: string;
  hasValue?: boolean;
  sensitive?: boolean;
  clearValue?: boolean;
}

export interface RetryPolicy {
  maxAttempts: number;
  retryWaitSeconds: number;
}

export interface TimeoutPolicy {
  connectTimeoutSeconds: number;
  requestTimeoutSeconds: number;
}

export interface DirectConnectionPolicy {
  split: number;
  maxConnectionsPerServer: number;
  minSplitSizeBytes: number;
}

export interface JobNetworkPolicy {
  downloadLimitBytesPerSecond: number;
  uploadLimitBytesPerSecond?: number;
  proxy: ProxyPolicy;
  userAgent?: string;
  httpHeaders?: HTTPHeaderPolicy[];
  retryPolicy: RetryPolicy;
  timeoutPolicy: TimeoutPolicy;
  directConnections?: DirectConnectionPolicy;
}

export interface JobNetworkPolicyOverride {
  downloadLimitBytesPerSecond?: number;
  uploadLimitBytesPerSecond?: number;
  proxy?: ProxyPolicy;
  proxyPassword?: string;
  clearProxyPassword?: boolean;
  userAgent?: string;
  httpHeaders?: HTTPHeaderPolicy[];
  retryPolicy?: RetryPolicy;
  timeoutPolicy?: TimeoutPolicy;
  directConnections?: DirectConnectionPolicy;
}

export interface SeedingPolicy {
  mode: SeedingMode;
  ratioLimit?: number;
  timeLimitSeconds?: number;
}

export interface CapabilityState {
  supported: boolean;
  mutableNow: boolean;
  startupOnly?: boolean;
  reason?: string;
  supportedProtocols?: string[];
  supportedFields?: string[];
}

export interface JobCapabilities {
  pause: CapabilityState;
  resume: CapabilityState;
  cancel: CapabilityState;
  retry: CapabilityState;
  downloadLimit: CapabilityState;
  uploadLimit: CapabilityState;
  proxy: CapabilityState;
  userAgent: CapabilityState;
  customHeaders: CapabilityState;
  retryPolicy: CapabilityState;
  timeoutPolicy: CapabilityState;
  connections: CapabilityState;
  fileSelection: CapabilityState;
  trackers: CapabilityState;
  seedingPolicy: CapabilityState;
  /** How many of the links are plain web links: only their engine can be chosen. */
  directLinks?: number;
}

export interface TrackerSource {
  id: string;
  name: string;
  url: string;
  enabled: boolean;
  refreshIntervalSeconds: number;
  lastCheckedAt?: string;
  lastSuccessAt?: string;
  lastError?: string;
  trackerCount: number;
}

export interface Category {
  id: string;
  name: string;
  directory: string;
  resolvedDirectory?: string;
  createdAt?: string;
  updatedAt?: string;
}

export interface CreateCategoryPayload {
  name: string;
  directory: string;
}

export interface UpdateCategoryPayload {
  name: string;
  directory: string;
}

export interface MediaFormat {
  formatId: string;
  ext: string;
  resolution: string;
  fileSize: number;
  vcodec: string;
  acodec: string;
  fps: number;
  quality: string;
  note: string;
  abr?: number;
}

export interface SubtitleTrack {
  language: string;
  name?: string;
  manual: boolean;
  auto: boolean;
  formats?: string[];
}

export interface SubtitleCapabilities {
  tracks: SubtitleTrack[];
  englishTranslationAvailable: boolean;
}

export type SubtitleMode = 'separate' | 'embed' | 'both';
export type SubtitleFormat = 'srt' | 'vtt';

export interface SubtitleOptions {
  languages: string[];
  includeAuto: boolean;
  englishTranslation: boolean;
  mode: SubtitleMode;
  format: SubtitleFormat;
}

export interface MediaInfo {
  title: string;
  duration: number;
  thumbnail: string;
  url: string;
  formats: MediaFormat[];
  selectedFormat?: string;
  bestAudioFormat?: MediaFormat;
  subtitles?: SubtitleCapabilities;
  subtitleOptions?: SubtitleOptions;
  isLive?: boolean;
}

export type TorrentFilePriority = 'skip' | 'normal' | 'high' | 'maximum';

export interface TorrentInfo {
  name: string;
  infoHash: string;
  totalSize: number;
  seeders: number;
  leechers: number;
  uploaded: number;
  uploadSpeed: number;
  ratio: number;
  seedingTimeSeconds: number;
}

export interface TorrentFile {
  index: number;
  path: string;
  size: number;
  progress: number;
  priority: TorrentFilePriority;
  selected: boolean;
}

export interface TorrentFileSelection {
  index: number;
  priority: TorrentFilePriority;
}

export interface Job {
  id: string;
  source: string;
  name: string;
  status: JobStatus;
  type: string;
  priority?: JobPriority;
  batchId?: string;
  categoryId?: string;
  destinationDir?: string;
  workDir?: string;
  conflictPolicy?: FilenameConflictPolicy;
  finalPath?: string;
  progress: number;
  totalBytes: number;
  completedBytes: number;
  speedBytesPerSecond: number;
  etaSeconds: number;
  error?: string;
  engine: string;
  mediaInfo?: MediaInfo;
  torrentInfo?: TorrentInfo;
  seedAfterComplete?: boolean;
  networkPolicy: JobNetworkPolicy;
  effectiveDownloadLimitBytesPerSecond: number;
  effectiveUploadLimitBytesPerSecond?: number;
  networkReconcilePending?: boolean;
  seedingPolicy?: SeedingPolicy;
  seedingStartedAt?: string;
  seedingStopReason?: string;
  customTrackers?: string[];
  createdAt: string;
  updatedAt: string;
}

export interface CreateJobRequest {
  source: string;
  priority?: JobPriority;
  categoryId?: string;
  destinationDir?: string;
  conflictPolicy?: FilenameConflictPolicy;
  networkPolicy?: JobNetworkPolicyOverride;
  seedingPolicy?: SeedingPolicy;
  trackers?: string[];
  engine?: DirectEngine;
}

/** A file in a folder that is shared on Google Drive. */
export interface SharedFile {
  name: string;
  /** The folders it lies in, beginning with the shared one and divided by "/". */
  folder: string;
  source: string;
}

/** Whether a finished file has the checksum that was given for it. */
export interface ChecksumResult {
  /** For example "SHA-256". */
  algorithm: string;
  /** Of the file. */
  checksum: string;
  matches: boolean;
}

export interface SharedFolder {
  name: string;
  files: SharedFile[];
  /** Google documents, which are no files. */
  documents: number;
  /** Folders whose content could not be read. */
  unread: number;
  /** There are more files or folders than listed. */
  truncated: boolean;
}

export interface BatchInput {
  source: string;
  /** Shown until the server tells the real name. */
  name?: string;
  /** A folder in the destination, divided by "/". */
  subfolder?: string;
  priority?: JobPriority;
  categoryId?: string;
  destinationDir?: string;
  conflictPolicy?: FilenameConflictPolicy;
  networkPolicy?: JobNetworkPolicyOverride;
  seedingPolicy?: SeedingPolicy;
  trackers?: string[];
  /** For plain web links; the others always use their own engine. */
  engine?: DirectEngine;
}

export interface CreateBatchRequest {
  inputs: BatchInput[];
  categoryId?: string;
  destinationDir?: string;
  conflictPolicy?: FilenameConflictPolicy;
  networkPolicy?: JobNetworkPolicyOverride;
  seedingPolicy?: SeedingPolicy;
  trackers?: string[];
}

export interface BatchItemResult {
  index: number;
  job?: Job;
  error?: {
    code: string;
    message: string;
  };
}

export interface CreateBatchResponse {
  batchId: string;
  created: number;
  failed: number;
  items: BatchItemResult[];
}

export interface BulkActionRequest {
  action: BulkAction;
  jobIds: string[];
}

export interface BulkItemResult {
  jobId: string;
  success: boolean;
  job?: Job;
  error?: {
    code: string;
    message: string;
  };
}

export interface BulkActionResponse {
  action: string;
  succeeded: number;
  failed: number;
  results: BulkItemResult[];
}

export interface QueuedJob {
  jobId: string;
  position: number;
  action: 'start' | 'resume';
  enqueuedAt: string;
  updatedAt: string;
  waitingReason?: string;
  job?: Job;
}

export interface QueueSnapshot {
  maxConcurrentDownloads: number;
  runningDownloads: number;
  queuedDownloads: number;
  pausedDownloads: number;
  /** When the download times begin again. Only while downloads wait for them. */
  hoursBeginAt?: string;
  items: QueuedJob[];
}

export interface StorageOverrides {
  defaultDownloadDirectory: boolean;
  temporaryDirectory: boolean;
  minimumFreeSpaceBytes: boolean;
  defaultConflictPolicy: boolean;
}

export interface StorageSettings {
  defaultDownloadDirectory: string;
  temporaryDirectory: string;
  minimumFreeSpaceBytes: number;
  defaultConflictPolicy: FilenameConflictPolicy;
  overrides?: StorageOverrides;
}

/** The times at which downloads may run, in the local time of the PC that downloads. */
export interface DownloadHours {
  enabled: boolean;
  /** Times of the day such as "23:00". An end that is not later than the beginning is on the next day. */
  from: string;
  to: string;
  /** The days on which the time begins: 0 is Sunday. */
  days: number[];
}

export interface AppSettings {
  queue?: {
    maxConcurrentDownloads: number;
    source?: string;
  };
  downloadHours?: DownloadHours;
  storage?: StorageSettings;
  maxConcurrentDownloads?: number;
  maxConcurrentSource?: string;
  network?: {
    globalDownloadLimitBytesPerSecond: number;
    proxy: ProxyPolicy;
    userAgent: string;
    httpHeaders: HTTPHeaderPolicy[];
    retryPolicy: RetryPolicy;
    timeoutPolicy: TimeoutPolicy;
    directConnections: DirectConnectionPolicy;
    /** Engine for new plain HTTP(S) downloads: '' = startup default (the built-in engine). */
    directEngine?: DirectEngine;
    torrentEngine?: TorrentEngine;
  };
  torrent?: {
    downloadLimitBytesPerSecond: number;
    uploadLimitBytesPerSecond: number;
    seedingPolicy: SeedingPolicy;
    applyTrackerSubscriptionsToNewTorrents: boolean;
    manageQBitGlobalNetworkSettings: boolean;
  };
  qbittorrent?: QBitSettings;
  /** The engine that new torrents get while network.torrentEngine is ''. */
  torrentEngineAutomatic?: TorrentEngine;
  /** The engine that new web links get while network.directEngine is ''. */
  directEngineAutomatic?: DirectEngine;
  /** What GoDownloader last noticed about aria2. */
  aria2?: { ready: boolean; checkedAt: string } | null;
  overrides?: Record<string, boolean>;
  applicationResults?: { target: string; status: string; code?: string; message?: string }[];
}

export interface QBitSettings {
  url: string;
  username: string;
  hasPassword: boolean;
  urlEnvironmentOverride: boolean;
  usernameEnvironmentOverride: boolean;
  passwordEnvironmentOverride: boolean;
}

export interface UpdateSettingsPayload {
  queue?: {
    maxConcurrentDownloads?: number;
  };
  downloadHours?: DownloadHours;
  storage?: {
    defaultDownloadDirectory?: string;
    temporaryDirectory?: string;
    minimumFreeSpaceBytes?: number;
    defaultConflictPolicy?: FilenameConflictPolicy;
  };
  network?: {
    globalDownloadLimitBytesPerSecond?: number;
    proxy?: ProxyPolicy;
    proxyPassword?: string;
    clearProxyPassword?: boolean;
    userAgent?: string;
    httpHeaders?: HTTPHeaderPolicy[];
    retryPolicy?: RetryPolicy;
    timeoutPolicy?: TimeoutPolicy;
    directConnections?: DirectConnectionPolicy;
    directEngine?: DirectEngine;
    torrentEngine?: TorrentEngine;
  };
  torrent?: {
    downloadLimitBytesPerSecond?: number;
    uploadLimitBytesPerSecond?: number;
    seedingPolicy?: SeedingPolicy;
    applyTrackerSubscriptionsToNewTorrents?: boolean;
    manageQBitGlobalNetworkSettings?: boolean;
  };
  qbittorrent?: {
    url?: string;
    username?: string;
    password?: string;
    clearPassword?: boolean;
  };
}

export interface SelectFormatRequest {
  formatId: string;
  subtitleOptions?: SubtitleOptions;
}

export type MediaAuthMode = 'none' | 'browser' | 'cookie_file';

export interface MediaAuthSettings {
  mode: MediaAuthMode;
  browser?: string;
  profile?: string;
  hasCookieFile: boolean;
}

export interface UpdateMediaAuthPayload {
  mode: MediaAuthMode;
  browser?: string;
  profile?: string;
}

export interface ApiError {
  error: {
    code: string;
    message: string;
  };
}

export interface SyncSnapshot {
  cursor: number;
  jobs: Job[];
  queue: QueueSnapshot;
  timestamp: string;
}

export type RecoveryIssueKind =
  | 'interrupted_media'
  | 'finalization_failed'
  | 'engine_unavailable'
  | 'external_state_unrecoverable'
  | 'torrent_metadata_unrecoverable';

export interface RecoveryIssue {
  jobId: string;
  kind: RecoveryIssueKind;
}

/** What happened to the links that were added together. The index is the position in the list that was sent. */
export interface AddDownloadsResult {
  failures: { index: number; source: string; message: string }[];
}

export interface RecoverySummary {
  reconciledFinalizations: number;
  reattachedTransfers: number;
  /** Torrents whose file list is loaded again. */
  restartedMetadataAcquisitions: number;
  /** Videos whose details are loaded again. */
  restartedMediaAnalyses?: number;
  /** Videos that were interrupted and start again by themselves. */
  requeuedMediaJobs?: number;
  interruptedMediaJobs: number;
  issues?: RecoveryIssue[];
}

// ----------------------------------------------------------------------------
// Managed tools (yt-dlp). Path-free by design: no executable paths or download URLs reach the UI.
// ----------------------------------------------------------------------------

export type YtdlpToolOwnership = 'managed' | 'legacy_managed_directory' | 'user_configured' | 'system_path' | 'none';

export interface YtdlpToolStatus {
  tool: string;
  available: boolean;
  version?: string;
  ownership: YtdlpToolOwnership;
  verificationStatus?: string;
  authenticated: boolean;
  managedVersion?: string;
  restartRequired: boolean;
  busy: boolean;
  platformSupported: boolean;
  canInstall: boolean;
  canUpdate: boolean;
  diagnostic?: string;
}

export interface ToolAcquisitionResult {
  tool: string;
  version: string;
  ownership: string;
  status: string;
  alreadyCurrent: boolean;
  restartRequired: boolean;
}

export type MediaDependencyState = 'available' | 'missing' | 'invalid' | 'probe_failed';
export type MediaDependencySource = 'user_configured' | 'system_path' | 'alongside_ffmpeg' | 'managed' | 'none';

/** Path-free status of an externally managed media tool (FFmpeg, FFprobe). */
export interface ExternalDependencyStatus {
  tool: string;
  state: MediaDependencyState;
  available: boolean;
  version?: string;
  ownership: string;
  source: MediaDependencySource;
  diagnostic?: string;
  restartRequired: boolean;
}

export interface MediaWorkflowReadiness {
  id: string;
  label: string;
  requires: string[];
  ready: boolean;
  advisory: boolean;
  diagnostic?: string;
}

export interface MediaDependencyStatus {
  ytdlp: YtdlpToolStatus;
  ffmpeg: ExternalDependencyStatus;
  ffprobe: ExternalDependencyStatus;
  javascriptRuntime: { detected: boolean; runtime?: string; source?: string; diagnostic: string; restartRequired?: boolean };
  workflows: MediaWorkflowReadiness[];
  /** FFmpeg and Deno installed by GoDownloader on the user's request (absent on older backends). */
  managedFfmpeg?: ManagedComponentStatus;
  managedDeno?: ManagedComponentStatus;
}

/** A media component GoDownloader can install on request (FFmpeg + FFprobe, Deno). */
export type ManagedComponent = 'ffmpeg' | 'deno';

export interface ManagedComponentStatus {
  component: ManagedComponent;
  installed: boolean;
  version?: string;
  installedAt?: string;
  source: string;
  canInstall: boolean;
  reason?: string;
}

export interface ManagedComponentResult {
  component: ManagedComponent;
  version: string;
  changed: boolean;
  restartRequired: boolean;
}

export interface ToolUpdateCheck {
  tool: string;
  currentVersion?: string;
  latestVersion: string;
  managed: boolean;
  updateAvailable: boolean;
}

/** Engine for new plain HTTP(S) downloads. 'native_http' is GoDownloader's built-in engine (the default). */
export type DirectEngine = '' | 'aria2' | 'native_http';

/** Engine for new torrents: '' = automatic, 'torrent' = GoDownloader's built-in engine. */
export type TorrentEngine = '' | 'torrent' | 'qbittorrent';
