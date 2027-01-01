import { useCallback, useEffect, useRef, useState } from 'react';
import { DownloadForm } from './components/DownloadForm';
import { DownloadsPanel } from './components/DownloadsPanel';
import { QueueSection } from './components/QueueSection';
import { SettingsPanel } from './components/SettingsPanel';
import { FormatSelector } from './components/FormatSelector';
import { TorrentFileSelector } from './components/TorrentFileSelector';
import { DeleteConfirmDialog } from './components/DeleteConfirmDialog';
import { NewLinkDialog } from './components/NewLinkDialog';
import { ConfirmDialog, type ConfirmAction } from './components/ConfirmDialog';
import { ShutdownDialog } from './components/ShutdownDialog';
import { RecoveryBanner, hasRecoveryInterventions } from './components/RecoveryBanner';
import { UpdateNotice } from './components/UpdateNotice';
import { AppShell } from './components/AppShell';
import type {
  AddDownloadsResult,
  SharedFile,
  AppSettings,
  BulkAction,
  BulkItemResult,
  FilenameConflictPolicy,
  Job,
  JobNetworkPolicyOverride,
  JobPriority,
  SeedingPolicy,
  SubtitleOptions,
  TorrentFileSelection,
  UpdateSettingsPayload,
} from './types';
import type { SettingsSection } from './settingsSections';
import { formatBytes } from './downloadUi';
import { canCancel, canPause, canReplaceLink, isEnded, removeJobs, upsertJob, upsertJobs } from './jobState';
import { useJobSelection } from './hooks/useJobSelection';
import { useJobSync } from './hooks/useJobSync';
import { useQueueRefresh } from './hooks/useQueueRefresh';
import { useShutdownPlan } from './hooks/useShutdownPlan';
import {
  bulkAction,
  cancelJob,
  createBatchJobs,
  createJob,
  deleteJob,
  getAppVersion,
  getCategories,
  getRecoverySummary,
  getSettings,
  hasDesktopFiles,
  hasShutdown,
  onFolderLink,
  openFolder,
  pauseJob,
  pickFolder,
  reorderQueue,
  replaceJobLink,
  resumeJob,
  retryJob,
  selectFormat,
  setJobPriority,
  showJobFile,
  shutDownNow,
  startTorrent,
  stopSeeding,
  updateSettings,
  uploadTorrent,
  type RecoverySummary,
} from './api';
import './App.css';

/** The most downloads the backend accepts in one call. */
const GROUP_SIZE = 100;
const MAX_LISTED_FAILURES = 10;
const LOAD_FAILED = 'Your downloads could not be loaded. GoDownloader tries again by itself.';

const BULK_FAILURE_TEXT: Record<BulkAction, string> = {
  pause: 'could not be paused',
  resume: 'could not be resumed',
  cancel: 'could not be cancelled',
  retry: 'could not be started again',
  delete: 'could not be removed from the list',
  run_now: 'could not be started',
};

/** A question that is open in front of the page. The ids are fixed when the question is asked. */
type Question = { kind: 'cancel' | 'remove' | 'clearFinished'; ids: string[] };

function groupsOf<T>(items: T[]): T[][] {
  const groups: T[][] = [];
  for (let start = 0; start < items.length; start += GROUP_SIZE) groups.push(items.slice(start, start + GROUP_SIZE));
  return groups;
}

function messageOf(err: unknown, fallback: string): string {
  return err instanceof Error && err.message ? err.message : fallback;
}

function isFinished(job: Job): boolean {
  return job.status === 'completed' || job.status === 'cancelled';
}

function App() {
  const { queueSnapshot, setQueueSnapshot, refreshQueue, reloadQueue } = useQueueRefresh();
  const { jobs, jobsRef, updateJobs, initialLoading, loadFailed, connectionState } = useJobSync({
    refreshQueue,
    setQueueSnapshot,
  });
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState('');
  const [loadFailureDismissed, setLoadFailureDismissed] = useState(false);
  const [recoverySummary, setRecoverySummary] = useState<RecoverySummary | null>(null);
  const [recoveryDismissed, setRecoveryDismissed] = useState(false);
  const [viewMode, setViewMode] = useState<'downloads' | 'queue'>('downloads');
  const [settings, setSettings] = useState<AppSettings | null>(null);
  const [settingsSection, setSettingsSection] = useState<SettingsSection | null>(null);
  const [categoriesVersion, setCategoriesVersion] = useState(0);
  const [categoryNames, setCategoryNames] = useState<ReadonlyMap<string, string>>(new Map());
  const [appVersion, setAppVersion] = useState<string | null>(null);
  const [question, setQuestion] = useState<Question | null>(null);
  const {
    selectedIds,
    setSelectedIds,
    toggleSelect: handleToggleSelect,
    selectVisible: handleSelectVisible,
    deselectVisible: handleDeselectVisible,
    clearSelection: handleClearSelection,
  } = useJobSelection(jobs);
  const [formatJobId, setFormatJobId] = useState<string | null>(null);
  const [torrentJobId, setTorrentJobId] = useState<string | null>(null);
  const [deleteJobId, setDeleteJobId] = useState<string | null>(null);
  const [newLinkJobId, setNewLinkJobId] = useState<string | null>(null);
  const [browserFolder, setBrowserFolder] = useState('');
  const settingsLoadedRef = useRef(false);
  const { shutdownPlan, planShutdown } = useShutdownPlan(setError);

  useEffect(
    () =>
      onFolderLink((link) => {
        setViewMode('downloads');
        setBrowserFolder(link);
      }),
    [],
  );

  const fetchSettings = useCallback(async () => {
    try {
      setSettings(await getSettings());
      settingsLoadedRef.current = true;
    } catch {
      // The settings dialog says that they are missing; opening it tries again.
    }
  }, []);

  useEffect(() => {
    void fetchSettings();
  }, [fetchSettings]);

  // The version label comes from the running build; nothing is shown until (or unless) it is known.
  useEffect(() => {
    let cancelled = false;
    void getAppVersion()
      .then((version) => {
        if (!cancelled) setAppVersion(version);
      })
      .catch(() => undefined);
    return () => {
      cancelled = true;
    };
  }, []);

  useEffect(() => {
    let cancelled = false;
    getRecoverySummary()
      .then((summary) => {
        if (!cancelled && hasRecoveryInterventions(summary)) setRecoverySummary(summary);
      })
      .catch((err) => {
        console.warn('Failed to fetch recovery summary:', err);
      });
    return () => {
      cancelled = true;
    };
  }, []);

  useEffect(() => {
    let cancelled = false;
    getCategories()
      .then((categories) => {
        if (!cancelled) setCategoryNames(new Map(categories.map((category) => [category.id, category.name])));
      })
      // Cards then show no category name, which is no reason to bother the user.
      .catch(() => undefined);
    return () => {
      cancelled = true;
    };
  }, [categoriesVersion]);

  const handleCategoriesChanged = useCallback(() => setCategoriesVersion((version) => version + 1), []);

  const openSettings = useCallback(
    (section: SettingsSection) => {
      setSettingsSection(section);
      if (!settingsLoadedRef.current) void fetchSettings();
    },
    [fetchSettings],
  );
  const handleOpenSettings = useCallback(() => openSettings('general'), [openSettings]);
  const handleViewUpdate = useCallback(() => openSettings('about'), [openSettings]);

  /** Runs one action for one download and shows in the error bar when it did not work. */
  const act = useCallback(
    async (action: () => Promise<Job | void>, fallback: string) => {
      try {
        const updated = await action();
        if (updated) updateJobs((current) => upsertJob(current, updated));
        setError('');
        reloadQueue();
      } catch (err: unknown) {
        setError(messageOf(err, fallback));
      }
    },
    [reloadQueue, updateJobs],
  );

  // Errors of the form are thrown back to it: it shows them next to the links.
  const handleDownload = useCallback(
    async (
      sources: string[],
      priority: JobPriority,
      categoryId?: string,
      destinationDir?: string,
      conflictPolicy?: FilenameConflictPolicy,
      networkPolicy?: JobNetworkPolicyOverride,
      seedingPolicy?: SeedingPolicy,
      trackers?: string[],
      files?: SharedFile[],
    ): Promise<AddDownloadsResult> => {
      setSubmitting(true);
      try {
        if (sources.length === 1 && !files) {
          const job = await createJob(
            sources[0],
            priority,
            categoryId,
            destinationDir,
            conflictPolicy,
            networkPolicy,
            seedingPolicy,
            trackers,
          );
          updateJobs((current) => upsertJob(current, job));
          refreshQueue();
          return { failures: [] };
        }

        const failures: AddDownloadsResult['failures'] = [];
        let answered = false;
        let firstError: unknown;
        for (const [groupIndex, group] of groupsOf(sources).entries()) {
          const offset = groupIndex * GROUP_SIZE;
          try {
            const response = await createBatchJobs(
              group.map((source, index) => ({
                source,
                name: files?.[offset + index].name,
                subfolder: files?.[offset + index].folder,
                priority,
                categoryId,
                destinationDir,
                conflictPolicy,
                networkPolicy,
                seedingPolicy,
                trackers,
              })),
            );
            answered = true;
            const added = response.items.map((item) => item.job).filter((job): job is Job => Boolean(job));
            updateJobs((current) => upsertJobs(current, added));
            for (const item of response.items) {
              if (item.job) continue;
              failures.push({
                index: offset + item.index,
                source: group[item.index],
                message: item.error?.message || 'This link could not be added.',
              });
            }
          } catch (err: unknown) {
            firstError ??= err;
            const message = messageOf(err, 'This link could not be added.');
            failures.push(...group.map((source, index) => ({ index: offset + index, source, message })));
          }
        }
        if (!answered) throw firstError;
        refreshQueue();
        return { failures };
      } catch (err: unknown) {
        throw err instanceof Error ? err : new Error('The download could not be added. Try again.');
      } finally {
        setSubmitting(false);
      }
    },
    [refreshQueue, updateJobs],
  );

  const handleUploadTorrent = useCallback(
    async (
      file: File,
      priority: JobPriority,
      categoryId?: string,
      destinationDir?: string,
      networkPolicy?: JobNetworkPolicyOverride,
      seedingPolicy?: SeedingPolicy,
      trackers?: string[],
    ) => {
      setSubmitting(true);
      try {
        const job = await uploadTorrent(
          file,
          priority,
          categoryId,
          destinationDir,
          networkPolicy,
          seedingPolicy,
          trackers,
        );
        updateJobs((current) => upsertJob(current, job));
        refreshQueue();
      } catch (err: unknown) {
        throw err instanceof Error ? err : new Error('The torrent file could not be added. Try again.');
      } finally {
        setSubmitting(false);
      }
    },
    [refreshQueue, updateJobs],
  );

  const handleJobUpdated = useCallback(
    (updated: Job) => updateJobs((current) => upsertJob(current, updated)),
    [updateJobs],
  );

  const runBulkAction = useCallback(
    async (action: BulkAction, ids: string[]) => {
      // The names are needed after the entries are gone.
      const names = new Map(jobsRef.current.map((job) => [job.id, job.name]));
      const failed: { id: string; message: string }[] = [];

      for (const group of groupsOf(ids)) {
        let results: BulkItemResult[];
        try {
          results = (await bulkAction(action, group)).results;
        } catch (err: unknown) {
          const message = messageOf(err, 'GoDownloader did not answer. Try again.');
          failed.push(...group.map((id) => ({ id, message })));
          continue;
        }

        const done = new Set(results.filter((result) => result.success).map((result) => result.jobId));
        const updated = results.map((result) => result.job).filter((job): job is Job => Boolean(job));
        updateJobs((current) => (action === 'delete' ? removeJobs(current, done) : upsertJobs(current, updated)));
        setSelectedIds((current) => new Set([...current].filter((id) => !done.has(id))));
        for (const result of results) {
          if (!result.success) failed.push({ id: result.jobId, message: result.error?.message || 'Try again.' });
        }
      }

      setError(failed.length > 0 ? bulkFailureText(action, ids.length, failed, names) : '');
      refreshQueue();
    },
    [jobsRef, refreshQueue, setSelectedIds, updateJobs],
  );

  const handleBulkAction = useCallback(
    async (action: BulkAction, eligibleIds: string[]) => {
      if (eligibleIds.length === 0) return;
      const eligible = new Set(eligibleIds);
      const losesData = jobsRef.current.some((job) => eligible.has(job.id) && canCancel(job) && job.completedBytes > 0);
      if (action === 'delete') setQuestion({ kind: 'remove', ids: eligibleIds });
      else if (action === 'cancel' && losesData) setQuestion({ kind: 'cancel', ids: eligibleIds });
      else await runBulkAction(action, eligibleIds);
    },
    [jobsRef, runBulkAction],
  );

  const handleClearFinished = useCallback(() => {
    const ids = jobsRef.current.filter(isFinished).map((job) => job.id);
    if (ids.length > 0) setQuestion({ kind: 'clearFinished', ids });
  }, [jobsRef]);

  const handleSetPriority = useCallback(
    (id: string, priority: JobPriority) =>
      act(() => setJobPriority(id, priority), 'The priority could not be changed. Try again.'),
    [act],
  );
  const handleReorderQueue = useCallback(
    (priority: JobPriority, ids: string[]) =>
      act(async () => {
        await reorderQueue(priority, ids);
      }, 'The order could not be changed. Try again.'),
    [act],
  );
  const cancelNow = useCallback(
    (id: string) => act(() => cancelJob(id), 'The download could not be cancelled. Try again.'),
    [act],
  );
  const handleCancel = useCallback(
    async (id: string) => {
      const job = jobsRef.current.find((candidate) => candidate.id === id);
      if (job && canCancel(job) && job.completedBytes > 0) setQuestion({ kind: 'cancel', ids: [id] });
      else await cancelNow(id);
    },
    [cancelNow, jobsRef],
  );
  const handleRunNow = useCallback(
    (id: string) =>
      act(async () => {
        const [result] = (await bulkAction('run_now', [id])).results;
        if (!result?.success) throw new Error(result?.error?.message);
        return result.job;
      }, 'The download could not be started. Try again.'),
    [act],
  );
  const handlePause = useCallback(
    (id: string) => act(() => pauseJob(id), 'The download could not be paused. Try again.'),
    [act],
  );
  const handleResume = useCallback(
    (id: string) => act(() => resumeJob(id), 'The download could not be resumed. Try again.'),
    [act],
  );
  const handleRetry = useCallback(
    (id: string) => act(() => retryJob(id), 'The download could not be started again. Try again.'),
    [act],
  );
  const handleStopSeeding = useCallback(
    (id: string) => act(() => stopSeeding(id), 'Seeding could not be stopped. Try again.'),
    [act],
  );
  const handleOpenFolder = useCallback(
    () => act(() => openFolder(), 'The download folder could not be opened.'),
    [act],
  );
  const handleShowFile = useCallback(
    (id: string) => act(() => showJobFile(id), 'The folder of this download could not be opened.'),
    [act],
  );
  const handlePlanShutdown = useCallback(
    (planned: boolean) => act(() => planShutdown(planned), 'The shutdown could not be changed. Try again.'),
    [act, planShutdown],
  );
  const handleShutDownNow = () => {
    shutDownNow().catch((err: unknown) => setError(messageOf(err, 'The PC could not be shut down.')));
  };

  const handleUpdateSettings = useCallback(
    async (payload: UpdateSettingsPayload) => {
      setSettings(await updateSettings(payload));
      refreshQueue();
    },
    [refreshQueue],
  );

  // The dialogs below stay open after an error and show it themselves.
  const handleDelete = useCallback(
    async (id: string, deleteFiles: boolean) => {
      await deleteJob(id, deleteFiles);
      updateJobs((current) => removeJobs(current, new Set([id])));
      refreshQueue();
    },
    [refreshQueue, updateJobs],
  );
  const handleNewLink = useCallback(
    async (id: string, link: string) => {
      const updated = await replaceJobLink(id, link);
      updateJobs((current) => upsertJob(current, updated));
      refreshQueue();
    },
    [refreshQueue, updateJobs],
  );
  const handleFormatSelected = useCallback(
    async (jobId: string, formatId: string, subtitleOptions?: SubtitleOptions) => {
      const updated = await selectFormat(jobId, formatId, subtitleOptions);
      updateJobs((current) => upsertJob(current, updated));
      setFormatJobId(null);
      refreshQueue();
    },
    [refreshQueue, updateJobs],
  );
  const handleStartTorrent = useCallback(
    async (jobId: string, files: TorrentFileSelection[], seedingPolicy: SeedingPolicy) => {
      const updated = await startTorrent(jobId, files, seedingPolicy);
      updateJobs((current) => upsertJob(current, updated));
      setTorrentJobId(null);
      refreshQueue();
    },
    [refreshQueue, updateJobs],
  );

  const formatJob = formatJobId ? jobs.find((j) => j.id === formatJobId) : null;
  const torrentJob = torrentJobId ? jobs.find((j) => j.id === torrentJobId) : null;
  const jobToDelete = deleteJobId ? jobs.find((j) => j.id === deleteJobId) : null;
  const newLinkJob = newLinkJobId ? jobs.find((j) => j.id === newLinkJobId && canReplaceLink(j)) : null;
  const newLinkSettled = newLinkJobId !== null && !newLinkJob;
  useEffect(() => {
    if (newLinkSettled) setNewLinkJobId(null); // otherwise the dialog would open again after the next failure
  }, [newLinkSettled]);

  const shownError = error || (loadFailed && !loadFailureDismissed ? LOAD_FAILED : '');
  const dismissError = () => {
    if (error) setError('');
    else setLoadFailureDismissed(true);
  };

  const confirmation = question && describeQuestion(question, jobs);
  const questionSettled = question !== null && confirmation === null;
  useEffect(() => {
    if (questionSettled) setQuestion(null);
  }, [questionSettled]);
  const closeQuestion = () => setQuestion(null);
  const answer = (action: () => void) => () => {
    setQuestion(null);
    action();
  };
  const confirmActions = (): ConfirmAction[] => {
    if (!question || !confirmation) return [];
    const { ids, pausable } = confirmation;
    const [id] = ids;
    if (question.kind !== 'cancel') {
      return [{ label: 'Remove from list', danger: true, onClick: answer(() => void runBulkAction('delete', ids)) }];
    }
    if (ids.length > 1) {
      return [
        { label: `Cancel ${ids.length} downloads`, danger: true, onClick: answer(() => void runBulkAction('cancel', ids)) },
      ];
    }
    return [
      ...(pausable ? [{ label: 'Pause', onClick: answer(() => void handlePause(id)) }] : []),
      { label: 'Cancel download', danger: true, onClick: answer(() => void cancelNow(id)) },
    ];
  };

  const secondsToShutdown = shutdownPlan?.secondsLeft ?? 0;
  const dialogOpen = Boolean(
    settingsSection || question || formatJobId || torrentJobId || deleteJobId || newLinkJob || secondsToShutdown > 0,
  );

  return (
    <>
      <AppShell
        viewMode={viewMode}
        downloadCount={jobs.length}
        queueCount={queueSnapshot?.queuedDownloads ?? 0}
        connectionState={connectionState}
        appVersion={appVersion}
        error={shownError}
        onDismissError={dismissError}
        onViewModeChange={setViewMode}
        onOpenSettings={handleOpenSettings}
      >
        <UpdateNotice settingsOpen={settingsSection !== null} onViewUpdate={handleViewUpdate} />

        {/* Stays mounted behind the queue: links may still be on their way, and the form shows which ones failed. */}
        <div className="mb-2.5" hidden={viewMode !== 'downloads'}>
          <DownloadForm
            onSubmit={handleDownload}
            onUploadTorrent={handleUploadTorrent}
            disabled={submitting}
            settings={settings}
            categoriesVersion={categoriesVersion}
            onOpenSettings={openSettings}
            onPickFolder={hasDesktopFiles() ? pickFolder : undefined}
            browserFolder={dialogOpen ? undefined : browserFolder}
            onBrowserFolderDone={() => setBrowserFolder('')}
          />
        </div>

        {viewMode === 'downloads' ? (
          <>
            {!recoveryDismissed && recoverySummary && (
              <RecoveryBanner summary={recoverySummary} onDismiss={() => setRecoveryDismissed(true)} />
            )}

            <DownloadsPanel
              jobs={jobs}
              initialLoading={initialLoading || (loadFailed && jobs.length === 0)}
              selectedIds={selectedIds}
              queueSnapshot={queueSnapshot}
              categoryNames={categoryNames}
              onToggleSelect={handleToggleSelect}
              onSelectVisible={handleSelectVisible}
              onDeselectVisible={handleDeselectVisible}
              onBulkAction={handleBulkAction}
              onClearSelection={handleClearSelection}
              onClearFinished={handleClearFinished}
              shutdownPlanned={shutdownPlan?.enabled}
              onPlanShutdown={hasShutdown() ? handlePlanShutdown : undefined}
              onRunNow={handleRunNow}
              onCancel={handleCancel}
              onPause={handlePause}
              onResume={handleResume}
              onRetry={handleRetry}
              onNewLink={setNewLinkJobId}
              onDelete={setDeleteJobId}
              onOpenFolder={handleOpenFolder}
              onShowFile={hasDesktopFiles() ? handleShowFile : undefined}
              onSelectFormat={setFormatJobId}
              onSelectTorrentFiles={setTorrentJobId}
              onStopSeeding={handleStopSeeding}
              onJobUpdated={handleJobUpdated}
              onOpenSettings={openSettings}
            />
          </>
        ) : (
          <QueueSection
            snapshot={queueSnapshot}
            onSetPriority={handleSetPriority}
            onReorder={handleReorderQueue}
            onRunNow={handleRunNow}
            onPause={handlePause}
            onResume={handleResume}
            onCancel={handleCancel}
          />
        )}
      </AppShell>

      {settingsSection && (
        <SettingsPanel
          settings={settings}
          initialSection={settingsSection}
          onSave={handleUpdateSettings}
          onCategoriesChanged={handleCategoriesChanged}
          onClose={() => setSettingsSection(null)}
        />
      )}

      {formatJob && (
        <FormatSelector job={formatJob} onSelect={handleFormatSelected} onClose={() => setFormatJobId(null)} />
      )}

      {torrentJob && (
        <TorrentFileSelector job={torrentJob} onStart={handleStartTorrent} onClose={() => setTorrentJobId(null)} />
      )}

      {jobToDelete && (
        <DeleteConfirmDialog job={jobToDelete} onConfirm={handleDelete} onClose={() => setDeleteJobId(null)} />
      )}

      {newLinkJob && <NewLinkDialog job={newLinkJob} onConfirm={handleNewLink} onClose={() => setNewLinkJobId(null)} />}

      {confirmation && (
        <ConfirmDialog
          title={confirmation.title}
          message={confirmation.message}
          closeLabel={confirmation.closeLabel}
          actions={confirmActions()}
          onClose={closeQuestion}
        />
      )}

      {/* The last one, so that it lies over every other dialog. */}
      {secondsToShutdown > 0 && (
        <ShutdownDialog
          secondsLeft={secondsToShutdown}
          onCancel={() => void handlePlanShutdown(false)}
          onShutDownNow={handleShutDownNow}
        />
      )}
    </>
  );
}

function bulkFailureText(
  action: BulkAction,
  total: number,
  failed: { id: string; message: string }[],
  names: ReadonlyMap<string, string>,
): string {
  const lines = failed
    .slice(0, MAX_LISTED_FAILURES)
    .map(({ id, message }) => `${names.get(id) || 'A download that is no longer in the list'}: ${message}`);
  if (failed.length > lines.length) lines.push(`and ${failed.length - lines.length} more`);
  const count = total === 1 ? 'The download' : `${failed.length} of ${total} downloads`;
  return [`${count} ${BULK_FAILURE_TEXT[action]}.`, ...lines].join('\n');
}

interface Confirmation {
  title: string;
  message?: string;
  closeLabel: string;
  ids: string[];
  pausable: boolean;
}

function isTorrent(job: Job): boolean {
  return job.type === 'torrent';
}

/** Files of torrents are never deleted. Other failed downloads lose the part that a retry would have continued. */
function removalText(jobs: Job[]): string {
  const losing = jobs.filter((job) => job.status === 'failed' && !isTorrent(job));
  if (losing.length === 0) return 'The downloaded files stay on your disk.';
  if (losing.length === jobs.length) {
    return `What ${jobs.length === 1 ? 'this download has' : 'these downloads have'} already loaded will be deleted.`;
  }
  const kept = jobs.some(isTorrent) ? 'Finished files and files of torrents' : 'Finished files';
  return `${kept} stay on your disk. What failed downloads have already loaded will be deleted.`;
}

const inQBittorrent = (job: Job) => job.engine !== 'torrent';

function cancelText(jobs: Job[]): string {
  if (jobs.every(isTorrent)) {
    const where = jobs.every(inQBittorrent) ? ' from qBittorrent' : '';
    return `The torrents are removed${where}. What they have already downloaded stays on your disk.`;
  }
  const kept = jobs.some(isTorrent) ? ' Files of torrents stay on your disk.' : '';
  return `What they have already downloaded will be deleted.${kept}`;
}

/** The text of a question, or null once there is nothing left to decide, for example because the download finished. */
function describeQuestion(question: Question, jobs: Job[]): Confirmation | null {
  const asked = new Set(question.ids);
  const stillPossible = question.kind === 'cancel' ? canCancel : question.kind === 'remove' ? isEnded : isFinished;
  const affected = jobs.filter((job) => asked.has(job.id) && stillPossible(job));
  if (affected.length === 0) return null;

  const ids = affected.map((job) => job.id);
  const [first] = affected;
  const n = affected.length;
  if (question.kind !== 'cancel') {
    const kind = question.kind === 'clearFinished' ? 'finished and cancelled ' : '';
    return {
      title: `Remove ${n} ${kind}${n === 1 ? 'download' : 'downloads'} from the list?`,
      message: removalText(affected),
      closeLabel: 'Keep in list',
      ids,
      pausable: false,
    };
  }
  if (n > 1) {
    return {
      title: `Cancel ${n} downloads?`,
      message: cancelText(affected),
      closeLabel: 'Keep downloads',
      ids,
      pausable: false,
    };
  }

  const pausable = canPause(first);
  const size = formatBytes(first.completedBytes);
  return {
    title: 'Cancel this download?',
    message: isTorrent(first)
      ? `The torrent is removed${inQBittorrent(first) ? ' from qBittorrent' : ''}. The ${size} already downloaded stay on your disk.` +
        (pausable ? ' To continue later, choose Pause instead.' : '')
      : `${size} already downloaded will be deleted.` + (pausable ? ' To keep it, choose Pause instead.' : ''),
    closeLabel: first.status === 'paused' ? 'Keep download' : 'Keep downloading',
    ids,
    pausable,
  };
}

export default App;
